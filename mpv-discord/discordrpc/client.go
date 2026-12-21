package discordrpc

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/tnychn/mpv-discord/discordrpc/payloads"
	"github.com/tnychn/mpv-discord/discordrpc/pipe"
)

type ClientError struct {
	Code    int
	Message string
}

func (err *ClientError) Error() string { return err.Message }

type Client struct {
	cid    string
	socket net.Conn
	// sendmu serializes writes: the main loop fires one Update goroutine per
	// tick, and concurrent writes to the same socket can interleave.
	sendmu sync.Mutex
}

func NewClient(cid string) *Client {
	return &Client{cid: cid}
}

func (c *Client) read() error {
	// A single Read can return a short buffer — the header split from the
	// body, or a READY payload larger than one buffer. Read the 8-byte
	// header, then exactly Length payload bytes.
	var header struct {
		OPCode int32
		Length int32
	}
	if err := binary.Read(c.socket, binary.LittleEndian, &header); err != nil {
		return err
	}
	if header.Length < 0 || header.Length > 4<<20 {
		return fmt.Errorf("discord-ipc: absurd frame length %d", header.Length)
	}
	data := make([]byte, header.Length)
	if _, err := io.ReadFull(c.socket, data); err != nil {
		return err
	}
	// parse payload
	var payload struct {
		// - case 1
		Code    int    `json:"code"`
		Message string `json:"message"`
		// - case 2
		Evt  string `json:"evt"`
		Data struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}
	// handle error (if any)
	if (payload.Code != 0 && payload.Message != "") || payload.Evt == "ERROR" {
		if payload.Message == "" { // ERROR events nest the details in data
			payload.Code, payload.Message = payload.Data.Code, payload.Data.Message
		}
		return &ClientError{payload.Code, payload.Message}
	}
	return nil
}

func (c *Client) send(opcode int, payload payloads.Payload) (err error) {
	// encode data into JSON format
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	// form the payload -> [header(opcode,length)][data]
	buffer := new(bytes.Buffer)
	_ = binary.Write(buffer, binary.LittleEndian, int32(opcode))
	_ = binary.Write(buffer, binary.LittleEndian, int32(len(data)))
	if _, err = buffer.Write(data); err != nil {
		return
	}
	// send out the payload
	if err = c.socket.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return
	}
	c.sendmu.Lock()
	_, err = c.socket.Write(buffer.Bytes())
	c.sendmu.Unlock()
	if err != nil {
		return
	}
	return nil // replies are consumed by drain()
}

func (c *Client) Open() error {
	conn, err := pipe.GetPipeSocket()
	if err != nil {
		return err
	}
	// Publish the socket only after the handshake succeeds, so IsClosed()
	// stays true until Discord has answered READY.
	handshake := &Client{cid: c.cid, socket: conn}
	if err := handshake.send(0, payloads.Handshake{V: "1", ClientID: c.cid}); err != nil {
		conn.Close()
		return err
	}
	// The handshake is the only reply worth blocking on.
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		conn.Close()
		return err
	}
	if err := handshake.read(); err != nil {
		conn.Close()
		return err
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		conn.Close()
		return err
	}
	c.socket = conn
	go handshake.drain()
	return nil
}

// drain consumes replies in the background. Discord can take several seconds
// to answer an update (for example while it fetches an external image), so
// updates must not wait for it. Unread replies would fill the socket buffer.
func (c *Client) drain() {
	for {
		err := c.read()
		if err == nil {
			continue
		}
		var rejected *ClientError
		if errors.As(err, &rejected) {
			log.Printf("(discord-ipc): update rejected: %v", err)
			continue
		}
		// Connection is gone: close it so the next write fails and reconnects.
		c.socket.Close()
		return
	}
}

func (c *Client) Close() error {
	defer func() {
		c.socket = nil
	}()
	return c.socket.Close()
}

func (c *Client) IsClosed() bool { return c.socket == nil }
