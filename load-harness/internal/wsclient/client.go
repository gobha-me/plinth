// Package wsclient dials /ws/events, authenticates with a session token,
// and implements a correlation-ID-matched request/response call loop.
package wsclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const controlWriteTimeout = 5 * time.Second

// Frame is a loose map mirroring the JSON message envelope used by the
// kernel WS protocol (see docs/icd/ICD-LH-0-load-harness-scaffold.md).
type Frame = map[string]any

// Client owns one /ws/events connection plus a single reader goroutine
// that demuxes frames by their "id" field.
type Client struct {
	conn      *websocket.Conn
	mu        sync.Mutex
	waiters   map[string]chan Frame
	closed    chan struct{}
	writes    chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// Dial opens the WS connection, sends {type:"auth",token:...}, waits for
// the server's {type:"connected"} frame, and starts the reader goroutine.
// httpBase looks like "http://host:port"; it is rewritten to ws://.
func Dial(ctx context.Context, httpBase, sessionToken string, timeout time.Duration) (*Client, error) {
	u, err := url.Parse(httpBase)
	if err != nil {
		return nil, err
	}
	scheme := "ws"
	if u.Scheme == "https" {
		scheme = "wss"
	}
	wsURL := scheme + "://" + u.Host + "/ws/events"

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	d := websocket.Dialer{}
	conn, _, err := d.DialContext(ctx, wsURL, http.Header{})
	if err != nil {
		return nil, fmt.Errorf("ws dial: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = conn.SetReadDeadline(deadline)
	_ = conn.SetWriteDeadline(deadline)

	if err := conn.WriteJSON(Frame{"type": "auth", "token": sessionToken}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("ws auth write: %w", err)
	}
	var connected Frame
	if err := conn.ReadJSON(&connected); err != nil {
		conn.Close()
		return nil, fmt.Errorf("ws auth read: %w", err)
	}
	if connected["type"] != "connected" {
		conn.Close()
		return nil, fmt.Errorf("ws auth: expected connected, got %v",
			connected["type"])
	}
	if !stop() || ctx.Err() != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("ws auth: %w", ctx.Err())
	}
	_ = conn.SetReadDeadline(time.Time{})

	c := &Client{
		conn:    conn,
		waiters: make(map[string]chan Frame),
		closed:  make(chan struct{}),
		writes:  make(chan struct{}, 1),
	}
	go c.readLoop()
	return c, nil
}

func (c *Client) readLoop() {
	defer close(c.closed)
	for {
		var f Frame
		if err := c.conn.ReadJSON(&f); err != nil {
			return
		}
		// Server-initiated frames (ping) get a pong response on this
		// same connection. Everything else is demuxed by id.
		if f["type"] == "ping" {
			ctx, cancel := context.WithTimeout(context.Background(), controlWriteTimeout)
			err := c.writeFrame(ctx, Frame{"type": "pong",
				"timestamp": f["timestamp"]})
			cancel()
			if err != nil {
				return
			}
			continue
		}
		id, _ := f["id"].(string)
		if id == "" {
			continue
		}
		c.mu.Lock()
		waiter, ok := c.waiters[id]
		if ok {
			delete(c.waiters, id)
		}
		c.mu.Unlock()
		if ok {
			waiter <- f
		}
	}
}

// writeFrame serializes data writes and includes time waiting for the writer
// in the operation deadline. A cancelled write invalidates the connection.
func (c *Client) writeFrame(ctx context.Context, frame Frame) error {
	select {
	case c.writes <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		return net.ErrClosed
	}
	defer func() { <-c.writes }()
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	_ = c.conn.SetWriteDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = c.conn.Close() })
	err := c.conn.WriteJSON(frame)
	if !stop() {
		return ctx.Err()
	}
	return err
}

// Call issues a {type:"call",id,signature,args} frame and blocks on the
// matching call_result / call_error response within the total timeout.
func (c *Client) Call(ctx context.Context, id, signature string, args any,
	timeout time.Duration) (Frame, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ch := make(chan Frame, 1)
	c.mu.Lock()
	c.waiters[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.waiters, id)
		c.mu.Unlock()
	}()

	if err := c.writeFrame(ctx, Frame{
		"type":      "call",
		"id":        id,
		"signature": signature,
		"args":      args,
	}); err != nil {
		return nil, fmt.Errorf("ws write: %w", err)
	}

	select {
	case f := <-ch:
		return f, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("ws call %q: %w", id, ctx.Err())
	case <-c.closed:
		return nil, fmt.Errorf("ws connection closed")
	}
}

// Close shuts the connection. Safe to call multiple times.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		_ = c.conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(controlWriteTimeout))
		c.closeErr = c.conn.Close()
		<-c.closed
	})
	return c.closeErr
}

// Raw exposes the underlying frame envelope — useful for tests that need
// to assert wire shape beyond call_result/call_error.
func (c *Client) Raw() *websocket.Conn { return c.conn }

// Ensure the json package is referenced (reserved for future binary
// frame decoding; gorilla's WriteJSON/ReadJSON are used for now).
var _ = json.Marshal
