// Package pglisten implements the external PG LISTEN subscriber fleet
// for the LH-1 storm tier (ICD-LH-1 §5).
//
// Each Subscriber owns its own pq.Listener on channel "plinth:realtime"
// (the single-channel fan-in per ICD-0.5.0). The Run loop parses each
// envelope's JSON, extracts payload.seq + payload.emit_started_at, and
// hands one observation per notify to the shared SubscriberRecorder.
//
// Reconnection: pq.Listener auto-reconnects on disconnect; the event
// callback logs ListenerEventReconnected to stderr but a reconnect is
// NOT treated as a notify loss (loss is signalled by gap detection
// against the producer-side emitted total in the recorder summary).
// Under the default 120s storm tier a reconnect is itself a secondary
// signal worth investigating (ICD §7.3).
package pglisten

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"time"

	"github.com/lib/pq"

	"github.com/gobha-me/plinth/load-harness/internal/observe"
)

const (
	channel        = "plinth:realtime"
	minReconnect   = 1 * time.Second
	maxReconnect   = 10 * time.Second
	startupTimeout = 30 * time.Second
)

// Subscriber wraps one pq.Listener + an ID used to tag observations.
type Subscriber struct {
	id       int
	listener *pq.Listener
	cancel   context.CancelFunc
	rec      *observe.SubscriberRecorder
}

// pq holds its listener lock during connection startup and LISTEN. Closing the
// raw socket independently of that lock interrupts either operation.
type listenerDialer struct {
	ctx    context.Context
	dialer net.Dialer
}

func (d *listenerDialer) Dial(network, address string) (net.Conn, error) {
	return d.dial(d.ctx, network, address)
}

func (d *listenerDialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(d.ctx, timeout)
	defer cancel()
	return d.dial(ctx, network, address)
}

func (d *listenerDialer) dial(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := d.dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(d.ctx, func() { _ = conn.Close() })
	return &listenerConn{Conn: conn, stop: stop}, nil
}

type listenerConn struct {
	net.Conn
	stop func() bool
}

func (c *listenerConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

// New opens a connection, starts a pq.Listener against the DSN, and
// subscribes to "plinth:realtime" within the startup context. The returned
// Subscriber owns the connection until Close.
func New(ctx context.Context, id int, dsn string, rec *observe.SubscriberRecorder) (*Subscriber, error) {
	eventCallback := func(ev pq.ListenerEventType, err error) {
		// Informational: reconnects are not lost-notify signals per se,
		// but they are secondary signals worth noticing (ICD §7.3).
		switch ev {
		case pq.ListenerEventConnected:
			log.Printf("pglisten sub=%d event=connected", id)
		case pq.ListenerEventDisconnected:
			log.Printf("pglisten sub=%d event=disconnected err=%v", id, err)
		case pq.ListenerEventReconnected:
			log.Printf("pglisten sub=%d event=reconnected", id)
		case pq.ListenerEventConnectionAttemptFailed:
			log.Printf("pglisten sub=%d event=attempt_failed err=%v", id, err)
		}
	}

	ctx, finishStartup := context.WithTimeout(ctx, startupTimeout)
	defer finishStartup()
	listenerCtx, cancelListener := context.WithCancel(context.Background())
	dialer := &listenerDialer{ctx: listenerCtx}
	listener := pq.NewDialListener(dialer, dsn, minReconnect, maxReconnect, eventCallback)
	sub := &Subscriber{id: id, listener: listener, cancel: cancelListener, rec: rec}

	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(closed)
		_ = sub.Close()
	})
	err := listener.Listen(channel)
	if !stop() {
		<-closed
		err = ctx.Err()
	} else if ctx.Err() != nil {
		_ = sub.Close()
		err = ctx.Err()
	} else if err != nil {
		_ = sub.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("pglisten sub=%d LISTEN %q: %w", id, channel, err)
	}
	return sub, nil
}

// Run blocks until ctx is cancelled, draining notifications into the
// recorder. Envelope parse errors increment the recorder's parse-error
// count but do not terminate the loop — a malformed envelope is itself
// a diagnostic signal (ICD §6.3 exit code 1) rather than a fatal
// harness error.
func (s *Subscriber) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case n, ok := <-s.listener.Notify:
			if !ok {
				return // listener closed
			}
			if n == nil {
				// pq.Listener delivers a nil on reconnect — the caller
				// is expected to resync; storm tier has no replay
				// protocol, so we just wait for the next real notify.
				continue
			}
			s.observe(n)
		}
	}
}

// observe parses one notification and hands it off to the recorder.
func (s *Subscriber) observe(n *pq.Notification) {
	received := time.Now().UnixMilli()

	// QuickJS's JSON serializer writes integer-valued JS numbers with a
	// trailing `.0` when they exceed int32 (Date.now() is ~1.7e12), so
	// json.Unmarshal into int64 rejects them. Accept both via float64
	// and truncate to int64 at the receiver — lossless for values under
	// 2^53 (Number.MAX_SAFE_INTEGER), which covers every realistic
	// Date.now() and harness seq.
	var envelope struct {
		Layer   string `json:"layer"`
		Channel string `json:"channel"`
		Payload struct {
			Seq           float64 `json:"seq"`
			EmitStartedAt float64 `json:"emit_started_at"`
		} `json:"payload"`
	}
	if err := json.Unmarshal([]byte(n.Extra), &envelope); err != nil {
		log.Printf("pglisten sub=%d parse error: %v (extra=%q)",
			s.id, err, trunc(n.Extra, 200))
		s.rec.ParseError()
		return
	}

	s.rec.Observe(observe.SubscriberObs{
		SubscriberID:   s.id,
		Channel:        envelope.Channel,
		Seq:            int64(envelope.Payload.Seq),
		EmitStartedAt:  int64(envelope.Payload.EmitStartedAt),
		ReceivedAtUnix: received,
	})
}

// Close shuts down the pq.Listener and drains its channel until the
// library's listener goroutine exits.
func (s *Subscriber) Close() error {
	s.cancel()
	err := s.listener.Close()
	for range s.listener.Notify {
	}
	return err
}

func trunc(v string, n int) string {
	if len(v) > n {
		return v[:n] + "...(truncated)"
	}
	return v
}
