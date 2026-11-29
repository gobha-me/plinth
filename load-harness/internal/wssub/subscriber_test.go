package wssub

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestSubscriberClose(t *testing.T) {
	writeFailure := errors.New("fixture write failure")
	for _, tc := range []struct {
		name          string
		writeError    error
		wantCloseCode int
	}{
		{name: "graceful", wantCloseCode: websocket.CloseNormalClosure},
		{name: "write failure", writeError: writeFailure, wantCloseCode: websocket.CloseAbnormalClosure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const channel = "fixture-channel"
			conn, peer, transport := subscriberSocketPair(t)
			sub := &Subscriber{channel: channel, conn: conn}
			transport.writeDeadlines = nil
			transport.writeError = tc.writeError

			start := time.Now()
			if err := sub.Close(); !errors.Is(err, tc.writeError) {
				t.Errorf("Close() error = %v, want %v", err, tc.writeError)
			}
			latest := time.Now().Add(10 * time.Second)
			if len(transport.writeDeadlines) == 0 {
				t.Error("Close() made no write attempt")
			}
			for _, deadline := range transport.writeDeadlines {
				if !deadline.After(start) || deadline.After(latest) {
					t.Errorf("shutdown write deadline = %v, want a bounded deadline after Close starts", deadline)
				}
			}

			if tc.writeError == nil {
				var frame struct {
					Type     string   `json:"type"`
					Channels []string `json:"channels"`
				}
				if err := peer.ReadJSON(&frame); err != nil {
					t.Fatalf("read unsubscribe: %v", err)
				}
				if frame.Type != "unsubscribe" || !slices.Equal(frame.Channels, []string{channel}) {
					t.Errorf("unsubscribe frame = %+v, want channel %q", frame, channel)
				}
			}
			_, _, err := peer.ReadMessage()
			if !websocket.IsCloseError(err, tc.wantCloseCode) {
				t.Errorf("peer end of stream = %v, want WebSocket close code %d", err, tc.wantCloseCode)
			}
		})
	}
}

type shutdownTestConn struct {
	net.Conn
	writeError     error
	writeDeadline  time.Time
	writeDeadlines []time.Time
}

func (c *shutdownTestConn) SetWriteDeadline(deadline time.Time) error {
	c.writeDeadline = deadline
	return c.Conn.SetWriteDeadline(deadline)
}

func (c *shutdownTestConn) Write(p []byte) (int, error) {
	c.writeDeadlines = append(c.writeDeadlines, c.writeDeadline)
	if c.writeError != nil {
		return 0, c.writeError
	}
	return c.Conn.Write(p)
}

func subscriberSocketPair(t *testing.T) (*websocket.Conn, *websocket.Conn, *shutdownTestConn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	peerReady := make(chan *websocket.Conn, 1)
	releasePeer := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		peer, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade fixture connection: %v", err)
			return
		}
		defer peer.Close()
		peerReady <- peer
		<-releasePeer
	}))
	t.Cleanup(func() {
		close(releasePeer)
		server.Close()
	})

	var transport *shutdownTestConn
	dialer := websocket.Dialer{
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			transport = &shutdownTestConn{Conn: conn}
			return transport, nil
		},
	}
	conn, _, err := dialer.DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial fixture connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	select {
	case peer := <-peerReady:
		if err := peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatalf("set peer read deadline: %v", err)
		}
		return conn, peer, transport
	case <-ctx.Done():
		t.Fatalf("wait for fixture peer: %v", ctx.Err())
		return nil, nil, nil
	}
}
