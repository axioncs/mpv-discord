package discordrpc

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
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
	// timeout when blocking for too long
	d := time.Now().Add(time.Second * 3)
	if err := c.socket.SetReadDeadline(d); err != nil {
		return err
	}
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
	c.sendmu.Lock()
	_, err = c.socket.Write(buffer.Bytes())
	c.sendmu.Unlock()
	if err != nil {
		return
	}
	// wait for response and read it
	// return c.read()
	return nil // NOTE: response error is not handled
}

func (c *Client) Open() (err error) {
	conn, err := pipe.GetPipeSocket()
	if err != nil {
		return
	}
	c.socket = conn
	if err = c.send(0, payloads.Handshake{V: "1", ClientID: c.cid}); err != nil {
		c.socket.Close()
		c.socket = nil
		return
	}
	// Discord replies to the handshake with READY or an error (e.g. invalid
	// client_id). Surface it — otherwise the client thinks it is connected
	// while every later update is silently rejected.
	if err = c.read(); err != nil {
		c.socket.Close()
		c.socket = nil
	}
	return
}

func (c *Client) Close() error {
	defer func() {
		c.socket = nil
	}()
	return c.socket.Close()
}

func (c *Client) IsClosed() bool { return c.socket == nil }
