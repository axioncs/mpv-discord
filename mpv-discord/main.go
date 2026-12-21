package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tnychn/mpv-discord/discordrpc"
	"github.com/tnychn/mpv-discord/mpvrpc"
)

var (
	client   *mpvrpc.Client
	presence *discordrpc.Presence
)

// urlCache maps thumbnail cache key -> uploaded URL, so we don't re-upload
// the same image on every poll tick. Guarded by thumbMu.
var urlCache = map[string]upload{}

type upload struct {
	url     string
	expires time.Time
}

// Upload endpoints; variables so tests can point them elsewhere.
var (
	catboxURL    = "https://catbox.moe/user/api.php"
	litterboxURL = "https://litterbox.catbox.moe/resources/internals/api.php"
)

// urlTTL stays below Litterbox's 72 hour retention; catbox links are permanent.
const urlTTL = 48 * time.Hour

// httpClient caps upload requests. Uploads run off the poll loop, so a
// slow host delays only the thumbnail, never presence updates.
var httpClient = &http.Client{Timeout: 15 * time.Second}

// Thumbnail resolution state. Uploads happen in a goroutine: the presence
// loop must never block on network I/O, and a failing host must not be
// retried every tick — that retry spiral against a host's rate limit is
// what made the thumbnail come and go.
var (
	thumbMu        sync.Mutex
	thumbUploading bool
	thumbFailAt    time.Time
	thumbFailKey   string
	thumbFailCount int
)

const (
	thumbBackoffBase = 15 * time.Second
	thumbBackoffMax  = 60 * time.Second
)

// thumbBackoffDelay returns the retry delay for the failCount-th consecutive
// failure of the same source: 15s, 30s, 60s, 60s, ... A fixed long backoff
// left a dead zone where a single transient failure hid the thumbnail for a
// whole minute.
func thumbBackoffDelay(failCount int) time.Duration {
	if failCount < 1 {
		failCount = 1
	}
	d := thumbBackoffBase << uint(failCount-1)
	if d > thumbBackoffMax {
		d = thumbBackoffMax
	}
	return d
}

// cacheKeyFor keys the upload cache by source. Local frame files are reused
// at a fixed path, so include the file's mtime — otherwise the next video's
// frame would serve the previous video's thumbnail from cache.
func cacheKeyFor(source string) string {
	if !strings.HasPrefix(source, "https://") {
		if fi, err := os.Stat(source); err == nil {
			return fmt.Sprintf("%s@%d", source, fi.ModTime().UnixNano())
		}
	}
	return source
}

func init() {
	log.SetOutput(os.Stdout)
	log.SetFlags(log.Lmsgprefix)

	client = mpvrpc.NewClient()
	presence = discordrpc.NewPresence(os.Args[2])
}

var currTime int64 = time.Now().Local().UnixMilli()

func refreshCurrTime() {
	currTime = time.Now().Local().UnixMilli()
}

// uploadThumbnail uploads a local image to the first host that accepts it and
// returns its public https URL. Neither host needs an account.
// catbox uploads are anonymous and permanent.
func uploadThumbnail(path string) (string, error) {
	image, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read local image: %w", err)
	}

	url, catboxErr := postImage(catboxURL, "fileToUpload", map[string]string{"reqtype": "fileupload"}, image)
	if catboxErr == nil {
		return url, nil
	}
	log.Printf("(thumbnail): catbox.moe failed: %v, trying Litterbox", catboxErr)

	fields := map[string]string{"reqtype": "fileupload", "time": "72h"}
	url, err = postImage(litterboxURL, "fileToUpload", fields, image)
	if err != nil {
		return "", fmt.Errorf("all hosts failed: catbox.moe: %v; Litterbox: %w", catboxErr, err)
	}
	return url, nil
}

// postImage sends a multipart upload whose response body is the file's URL.
func postImage(endpoint, fileField string, fields map[string]string, image []byte) (string, error) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
			return "", err
		}
	}
	part, err := writer.CreateFormFile(fileField, "thumbnail.jpg")
	if err != nil {
		return "", err
	}
	if _, err := part.Write(image); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequest("POST", endpoint, body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("User-Agent", "mpv-discord (+https://github.com/axioncs/mpv-discord)")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", err
	}
	result := strings.TrimSpace(string(data))
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(result, "https://") {
		return "", fmt.Errorf("HTTP %d: %.120s", resp.StatusCode, result)
	}
	return result, nil
}

// getThumbnailImageKey reads the thumbnail source set by discord.lua (either
// a YouTube https:// URL or a local file path set via user-data) and returns
// the image key to use right now: "mpv" until the background upload finishes,
// then the uploaded URL. Never blocks the caller on network I/O.
func getThumbnailImageKey() string {
	source, err := client.GetPropertyString("user-data/discord-thumbnail")
	if err != nil {
		log.Printf("(thumbnail): property read error: %v", err)
		return "mpv"
	}
	source = strings.TrimSpace(source)
	// mpv sometimes returns the value JSON-encoded with surrounding quotes — strip them
	source = strings.Trim(source, "\"")
	source = strings.TrimSpace(source)
	if source == "" || source == "mpv" {
		return "mpv"
	}
	// Directly fetchable https sources (e.g. YouTube thumbnails) go straight
	// through: Discord's image proxy fetches them reliably, and re-hosting
	// them elsewhere only adds a third-party failure point.
	if strings.HasPrefix(source, "https://") {
		return source
	}
	key := cacheKeyFor(source)

	thumbMu.Lock()
	if cached, ok := urlCache[key]; ok && time.Now().Before(cached.expires) {
		thumbMu.Unlock()
		return cached.url
	}
	if thumbUploading {
		thumbMu.Unlock()
		return "mpv" // upload in flight; keep the placeholder for this tick
	}
	if thumbFailKey == key && time.Since(thumbFailAt) < thumbBackoffDelay(thumbFailCount) {
		thumbMu.Unlock()
		return "mpv" // backing off after recent failures for this source
	}
	thumbUploading = true
	thumbMu.Unlock()

	log.Printf("(thumbnail): uploading %s ...", source)
	go func() {
		url, err := uploadThumbnail(source)
		thumbMu.Lock()
		defer thumbMu.Unlock()
		thumbUploading = false
		if err != nil {
			if thumbFailKey != key {
				thumbFailCount = 0 // different source failed; restart its count
			}
			thumbFailKey = key
			thumbFailAt = time.Now()
			thumbFailCount++
			log.Printf("(thumbnail): upload failed: %v (retry #%d in %s)",
				err, thumbFailCount, thumbBackoffDelay(thumbFailCount))
			return
		}
		thumbFailCount = 0
		urlCache[key] = upload{url, time.Now().Add(urlTTL)}
		log.Printf("(thumbnail): %s -> %s", source, url)
	}()
	return "mpv"
}

// clamp fits text into Discord's 2..128 character limit; anything outside it
// makes Discord reject the whole update.
func clamp(s string) string {
	r := []rune(s)
	if len(r) > 128 {
		return string(r[:127]) + "…"
	}
	if len(r) == 1 {
		return s + " "
	}
	return s
}

func getActivity() (activity discordrpc.Activity, err error) {
	getProperty := func(key string) (prop interface{}) {
		prop, _ = client.GetProperty(key) // unavailable property is not fatal
		return
	}
	getPropertyString := func(key string) (prop string) {
		prop, _ = client.GetPropertyString(key)
		return
	}

	// Refresh first: property reads below can take a while (thumbnail
	// upload), and the timestamp math must be anchored to wall clock, not
	// to whenever the reads finished.
	refreshCurrTime()

	// Large Image
	activity.LargeImageKey = getThumbnailImageKey()
	activity.LargeImageText = "mpv"
	if version := getPropertyString("mpv-version"); version != "" {
		// version looks like "v0.40.0" — strip the leading "v"
		activity.LargeImageText += " " + strings.TrimPrefix(strings.TrimPrefix(version, "mpv "), "v")
	}

	// Details
	activity.Details = getPropertyString("media-title")
	fileFormat := getPropertyString("file-format")
	metaTitle := getProperty("metadata/by-key/Title")
	metaArtist := getProperty("metadata/by-key/Artist")
	metaAlbum := getProperty("metadata/by-key/Album")
	if metaTitle != nil {
		activity.Details = metaTitle.(string)
	}

	// State
	// vid/aid are numbers when a track is selected and false otherwise.
	// Cover art counts as a video track, so exclude it.
	_, hasAudio := getProperty("aid").(float64)
	_, hasVideo := getProperty("vid").(float64)
	if albumart, ok := getProperty("current-tracks/video/albumart").(bool); ok && albumart {
		hasVideo = false
	}
	kind := "Video"
	activity.Type = 3 // Watching
	if !hasVideo && hasAudio {
		kind = "Audio"
		activity.Type = 2 // Listening
	}
	var parts []string
	if artist, ok := metaArtist.(string); ok {
		parts = append(parts, "by "+artist)
	}
	if album, ok := metaAlbum.(string); ok {
		parts = append(parts, "on "+album)
	}
	activity.State = strings.Join(parts, " ")
	if activity.State == "" {
		activity.State = kind + ": " + fileFormat
	}
	activity.Details = clamp(activity.Details)
	activity.State = clamp(activity.State)

	// Small Image
	buffering := getProperty("paused-for-cache")
	pausing := getProperty("pause")
	loopingFile := getPropertyString("loop-file")
	loopingPlaylist := getPropertyString("loop-playlist")
	if buffering != nil && buffering.(bool) {
		activity.SmallImageKey = "buffer"
		activity.SmallImageText = "Buffering"
	} else if pausing != nil && pausing.(bool) {
		activity.SmallImageKey = "pause"
		activity.SmallImageText = "Paused"
	} else if loopingFile != "no" || loopingPlaylist != "no" {
		activity.SmallImageKey = "loop"
		activity.SmallImageText = "Looping"
	} else {
		activity.SmallImageKey = "play"
		activity.SmallImageText = "Playing"
	}
	if percentage := getProperty("percent-pos"); percentage != nil {
		activity.SmallImageText += fmt.Sprintf(" (%d%%)", int(percentage.(float64)))
	}
	if pcount := getProperty("playlist-count"); pcount != nil && int(pcount.(float64)) > 1 {
		if ppos := getProperty("playlist-pos-1"); ppos != nil {
			activity.SmallImageText += fmt.Sprintf(" [%d/%d]", int(ppos.(float64)), int(pcount.(float64)))
		}
	}

	// Timestamps — nil while no file is loaded (e.g. presence started via
	// keybinding on an empty player); skip instead of panicking. Refresh
	// currTime *before* computing so the start timestamp tracks wall clock
	// instead of drifting a tick behind on every update.
	if pausing != nil && !pausing.(bool) {
		if duration, ok := getProperty("duration").(float64); ok {
			if timePos, ok := getProperty("time-pos").(float64); ok {
				startTimePos := currTime - int64(timePos*1000)
				activity.Timestamps = &discordrpc.ActivityTimestamps{
					Start: startTimePos,
					End:   startTimePos + int64(duration*1000),
				}
			}
		}
	}
	return
}

func openClient() {
	if err := client.Open(os.Args[1]); err != nil {
		log.Fatalln(err)
	}
	log.Println("(mpv-ipc): connected")
}

func openPresence() {
	var lastErr string
	for range time.Tick(500 * time.Millisecond) {
		if client.IsClosed() {
			return
		}
		err := presence.Open()
		if err == nil {
			break
		}
		// Log once per distinct failure instead of spamming every retry
		if msg := err.Error(); msg != lastErr {
			lastErr = msg
			log.Printf("(discord-ipc): not connected yet: %v", err)
		}
	}
	log.Println("(discord-ipc): connected")
}

func main() {
	defer func() {
		if !client.IsClosed() {
			if err := client.Close(); err != nil {
				log.Fatalln(err)
			}
			log.Println("(mpv-ipc): disconnected")
		}
		if !presence.IsClosed() {
			if err := presence.Close(); err != nil {
				log.Fatalln(err)
			}
			log.Println("(discord-ipc): disconnected")
		}
	}()

	openClient()
	go openPresence()

	for range time.Tick(time.Second) {
		// mpv gone: stop polling, tear down, and let Discord clear the
		// presence instead of leaving a frozen one behind.
		if client.IsClosed() {
			break
		}
		activity, err := getActivity()
		if err != nil {
			if errors.Is(err, syscall.EPIPE) {
				break
			} else if !errors.Is(err, io.EOF) {
				log.Println(err)
				continue
			}
		}
		if !presence.IsClosed() {
			if err := presence.Update(activity); err != nil {
				log.Printf("(discord-ipc): %v, reconnecting...", err)
				_ = presence.Close()
				go openPresence()
				// wait for the new connection before sending again
				for presence.IsClosed() && !client.IsClosed() {
					time.Sleep(500 * time.Millisecond)
				}
			}
		}
	}
}
