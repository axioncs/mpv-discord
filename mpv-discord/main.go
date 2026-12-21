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

// urlCache maps thumbnail cache key -> uploaded Litterbox URL, so we don't
// re-upload the same image on every poll tick. Guarded by thumbMu.
var urlCache = map[string]string{}

// httpClient caps Litterbox requests. Uploads run off the poll loop, so a
// slow host delays only the thumbnail, never presence updates.
var httpClient = &http.Client{Timeout: 15 * time.Second}

// Thumbnail resolution state. Uploads happen in a goroutine: the presence
// loop must never block on network I/O, and a failing host must not be
// retried every tick — that retry spiral against Litterbox's rate limit is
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

// uploadToLitterbox uploads a local file path or remote https:// URL to
// Litterbox (litterbox.catbox.moe) with a 72h expiry. No account or API key
// needed. Returns a clean https://litter.catbox.moe/XXXXXX.jpg URL.
func uploadToLitterbox(imageSource string) (string, error) {
	var imageBytes []byte
	var err error

	imageSource = strings.TrimSpace(imageSource)
	if strings.HasPrefix(imageSource, "https://") {
		resp, err := httpClient.Get(imageSource)
		if err != nil {
			return "", fmt.Errorf("failed to download image: %w", err)
		}
		defer resp.Body.Close()
		imageBytes, err = io.ReadAll(resp.Body)
		if err != nil {
			return "", fmt.Errorf("failed to read image body: %w", err)
		}
	} else {
		imageBytes, err = os.ReadFile(imageSource)
		if err != nil {
			return "", fmt.Errorf("failed to read local image: %w", err)
		}
	}

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	writer.WriteField("reqtype", "fileupload")
	writer.WriteField("time", "72h")
	part, _ := writer.CreateFormFile("fileToUpload", "thumbnail.jpg")
	part.Write(imageBytes)
	writer.Close()

	req, _ := http.NewRequest("POST", "https://litterbox.catbox.moe/resources/internals/api.php", body)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read Litterbox response: %w", err)
	}
	result := strings.TrimSpace(string(respBytes))
	log.Printf("(thumbnail): Litterbox response: %s", result)

	if !strings.HasPrefix(result, "https://") {
		return "", fmt.Errorf("Litterbox upload failed: %s", result)
	}
	return result, nil
}

// getThumbnailImageKey reads the thumbnail source set by discord.lua (either
// a YouTube https:// URL or a local file path set via user-data) and returns
// the image key to use right now: "mpv" until the background upload finishes,
// then the Litterbox URL. Never blocks the caller on network I/O.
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
	// them on Litterbox only adds a third-party failure point.
	if strings.HasPrefix(source, "https://") {
		return source
	}
	key := cacheKeyFor(source)

	thumbMu.Lock()
	if cached, ok := urlCache[key]; ok {
		thumbMu.Unlock()
		return cached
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
		lbURL, err := uploadToLitterbox(source)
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
			log.Printf("(thumbnail): Litterbox upload failed: %v (retry #%d in %s)",
				err, thumbFailCount, thumbBackoffDelay(thumbFailCount))
			return
		}
		thumbFailCount = 0
		urlCache[key] = lbURL
		log.Printf("(thumbnail): %s -> %s", source, lbURL)
	}()
	return "mpv"
}

func getActivity() (activity discordrpc.Activity, err error) {
	getProperty := func(key string) (prop interface{}) {
		prop, err = client.GetProperty(key)
		return
	}
	getPropertyString := func(key string) (prop string) {
		prop, err = client.GetPropertyString(key)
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
		activity.LargeImageText += " " + version[1:]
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
	if metaArtist != nil {
		activity.State += " by " + metaArtist.(string)
	}
	if metaAlbum != nil {
		activity.State += " on " + metaAlbum.(string)
	}
	if activity.State == "" {
		if aid, ok := getProperty("aid").(string); !ok || aid != "false" {
			activity.Type = 2
			activity.State += "Audio"
		}
		activity.State += "/"
		if vid, ok := getProperty("vid").(string); !ok || vid != "false" {
			activity.State += "Video"
			activity.Type = 3
		}
		activity.State += (": " + fileFormat)
	}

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
			go func() {
				if err = presence.Update(activity); err != nil {
					if errors.Is(err, syscall.EPIPE) {
						if err = presence.Close(); err != nil {
							log.Fatalln(err)
						}
						log.Println("(discord-ipc): reconnecting...")
						go openPresence()
					} else if !errors.Is(err, io.EOF) {
						log.Println(err)
					}
				}
			}()
		}
	}
}
