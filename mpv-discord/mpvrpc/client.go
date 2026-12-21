package mpvrpc

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"sync"

	"github.com/tnychn/mpv-discord/mpvrpc/pipe"
)

var ErrClosed = errors.New("mpv-ipc: connection closed")

type Client struct {
	reqid  int
	socket net.Conn

	mutex    *sync.Mutex
	qchan    chan struct{}
	requests map[int]*request
}

func NewClient() *Client {
	client := &Client{reqid: 1}
	client.mutex = new(sync.Mutex)
	// Buffered so Close() never blocks when readloop has already exited
	client.qchan = make(chan struct{}, 1)
	client.requests = make(map[int]*request)
	return client
}

func (c *Client) Open(path string) (err error) {
	c.socket, err = pipe.GetPipeSocket(path)
	go c.readloop()
	return
}

func (c *Client) readloop() {
	reader := bufio.NewReader(c.socket)
	for {
		select {
		case <-c.qchan:
			return
		default:
		}
		if c.socket == nil {
			return
		}
		// read data from socket
		data, err := reader.ReadBytes('\n')
		if err != nil {
			// Connection died (mpv exited). Fail in-flight requests so the
			// main loop unblocks instead of waiting on a response that will
			// never arrive, then mark the client closed. (A bare `break`
			// here would only exit the select, spinning on EOF forever.)
			c.failPending(ErrClosed)
			c.shutdown()
			return
		}
		// unmarshal received data
		var res response
		if err = json.Unmarshal(data, &res); err != nil {
			continue
		}
		// handle response
		c.mutex.Lock()
		if res.Event != "" {
			// NOTE: event is not handled
		} else if req, ok := c.requests[res.RequestID]; ok {
			delete(c.requests, res.RequestID)
			req.reschan <- &res
		}
		c.mutex.Unlock()
	}
}

// failPending wakes every waiter with an error so no goroutine blocks on a
// dead connection.
func (c *Client) failPending(err error) {
	c.mutex.Lock()
	pending := make([]*request, 0, len(c.requests))
	for _, req := range c.requests {
		pending = append(pending, req)
	}
	c.requests = make(map[int]*request)
	c.mutex.Unlock()
	for _, req := range pending {
		req.reschan <- &response{Error: err.Error()}
	}
}

func (c *Client) shutdown() {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.socket != nil {
		c.socket.Close()
		c.socket = nil
	}
}

func (c *Client) write(req *request) (*request, error) {
	defer func() { c.reqid += 1 }()
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	// Register the request BEFORE sending. mpv can answer in microseconds; if
	// the response arrived between Write and registration the readloop would
	// drop it and the caller would block in Response() forever (the daemon
	// froze on exactly this when ffmpeg extraction preempted the writer).
	c.mutex.Lock()
	sock := c.socket
	if sock == nil {
		c.mutex.Unlock()
		return nil, ErrClosed
	}
	c.requests[req.RequestID] = req
	c.mutex.Unlock()
	if _, err = sock.Write(append(data, '\n')); err != nil {
		c.mutex.Lock()
		delete(c.requests, req.RequestID)
		c.mutex.Unlock()
		return nil, err
	}
	return req, nil
}

func (c *Client) Call(cmd string, args ...interface{}) (interface{}, error) {
	req, err := c.write(newRequest(c.reqid, cmd, args...))
	if err != nil {
		return nil, err
	}
	return req.Response()
}

func (c *Client) GetProperty(key string) (interface{}, error) {
	return c.Call("get_property", key)
}

func (c *Client) GetPropertyString(key string) (string, error) {
	value, err := c.Call("get_property_string", key)
	if err != nil {
		return "", err
	}
	if value == nil {
		value = ""
	}
	return value.(string), nil
}

func (c *Client) Close() error {
	defer func() {
		c.socket = nil
	}()
	c.qchan <- struct{}{}
	return c.socket.Close()
}

func (c *Client) IsClosed() bool { return c.socket == nil }
