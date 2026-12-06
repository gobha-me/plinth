// Black-box lifecycle regressions for lh0.
// Run from the repository root:
//
//	go test -C load-harness ../tests/load-harness/lh0_interrupt_test.go
package lh0_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const channel = "plinth:ext:lh1storm:stormevent"

var auditActions = []string{
	"realtime.broker.subscribe_denied",
	"realtime.broker.dispatch_skipped",
	"realtime.broker.extension_drained",
	"realtime.notify.rejected",
	"realtime.listener.reconnected",
}

type interruptCase struct {
	name         string
	signal       os.Signal
	wsOnly       bool
	auditBody    string // first action only; empty means a valid zero count
	sidecarError bool
	snapshotFail bool
	wantExit     int
}

func buildLH0(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "lh0")
	build := exec.Command("go", "build", "-o", binary, "./cmd/lh0")
	build.Dir = filepath.Join("..", "..", "load-harness")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build lh0: %v\n%s", err, out)
	}

	return binary
}

func TestInterruptedFanoutDiagnostics(t *testing.T) {
	binary := buildLH0(t)
	for _, tc := range []interruptCase{
		{name: "sigint-clean", signal: os.Interrupt},
		{name: "sigterm-clean", signal: syscall.SIGTERM},
		{name: "nonzero-audit-count", signal: syscall.SIGTERM, auditBody: `{"total":1}`, wantExit: 1},
		{name: "missing-audit-count-ws-only", signal: os.Interrupt, wsOnly: true, auditBody: `{}`, wantExit: 1},
		{name: "failed-sidecar-read", signal: syscall.SIGTERM, sidecarError: true, wantExit: 1},
		{name: "failed-package-snapshot", signal: os.Interrupt, snapshotFail: true, wantExit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testInterruptedFanout(t, binary, tc)
		})
	}
}

func testInterruptedFanout(t *testing.T, binary string, tc interruptCase) {
	archive := filepath.Join(t.TempDir(), "fixture.zip")
	if err := os.WriteFile(archive, []byte("fictional fixture archive"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var mu sync.Mutex
	var connections sync.WaitGroup
	var diagnostics []string
	var logins, uploads int
	record := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		diagnostics = append(diagnostics, s)
	}

	// Producer's second call proves the first result was consumed and counted.
	// The subscriber echoes a heartbeat after receiving the first event, which
	// proves the event was processed before that first result is released.
	firstCall := make(chan struct{})
	eventObserved := make(chan struct{})
	secondCall := make(chan struct{})
	upgrader := websocket.Upgrader{}
	wsHandler := func(w http.ResponseWriter, r *http.Request) {
		connections.Add(1)
		defer connections.Done()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		deadline, _ := ctx.Deadline()
		_ = conn.SetReadDeadline(deadline)
		_ = conn.SetWriteDeadline(deadline)
		read := func() (map[string]any, bool) {
			var frame map[string]any
			if err := conn.ReadJSON(&frame); err != nil {
				t.Errorf("fixture read: %v", err)
				return nil, false
			}
			return frame, true
		}
		write := func(frame map[string]any) bool {
			if err := conn.WriteJSON(frame); err != nil {
				t.Errorf("fixture write: %v", err)
				return false
			}
			return true
		}
		auth, ok := read()
		if !ok {
			return
		}
		if auth["type"] != "auth" {
			t.Errorf("unexpected auth frame: %v", auth)
			return
		}
		if !write(map[string]any{"type": "connected"}) {
			return
		}
		req, ok := read()
		if !ok {
			return
		}
		if req["type"] == "subscribe" {
			if auth["token"] != "fixture-2" {
				t.Errorf("subscriber used wrong fixture session: %v", auth)
			}
			if !write(map[string]any{"type": "subscribed", "channels": []string{channel}}) {
				return
			}
			select {
			case <-firstCall:
			case <-ctx.Done():
				return
			}
			if !write(map[string]any{
				"type": "event", "channel": channel,
				"payload": map[string]any{"payload": map[string]any{
					"seq": 1, "emit_started_at": time.Now().UnixMilli(),
				}},
			}) || !write(map[string]any{"type": "ping", "timestamp": 42}) {
				return
			}
			pong, ok := read()
			if !ok {
				return
			}
			if pong["type"] != "pong" || pong["timestamp"] != float64(42) {
				t.Errorf("expected heartbeat acknowledgement: %v", pong)
				return
			}
			close(eventObserved)
			unsub, ok := read()
			if ok && unsub["type"] != "unsubscribe" {
				t.Errorf("expected unsubscribe, got %v", unsub)
			}
			return
		}
		if req["type"] != "call" {
			t.Errorf("expected call, got %v", req)
			return
		}
		result := map[string]any{"type": "call_result", "id": req["id"]}
		switch req["signature"] {
		case "lh2sidecar:1:install_subscription":
			if auth["token"] != "fixture-1" || tc.wsOnly {
				t.Errorf("unexpected sidecar installation: %v", auth)
			}
			write(result)
		case "lh2sidecar:1:read_counters":
			record("sidecar")
			if auth["token"] != "fixture-1" || tc.wsOnly {
				t.Errorf("unexpected sidecar read: %v", auth)
			}
			if tc.sidecarError {
				result["type"], result["code"] = "call_error", "fixture-error"
			} else {
				result["value"] = map[string]any{"observed": 1, "lags": []int{1}, "channel": channel}
			}
			write(result)
		case "lh1storm:1:burst":
			if auth["token"] != "fixture-3" {
				t.Errorf("producer used wrong fixture session: %v", auth)
			}
			close(firstCall)
			select {
			case <-eventObserved:
			case <-ctx.Done():
				return
			}
			result["value"] = map[string]any{"emitted": 1}
			if !write(result) {
				return
			}
			next, ok := read()
			if !ok {
				return
			}
			if next["type"] != "call" || next["signature"] != "lh1storm:1:burst" || next["id"] == req["id"] {
				t.Errorf("expected distinct second burst: %v", next)
				return
			}
			close(secondCall)
			// Deliberately withhold the response: cancellation must release
			// the outstanding worker call without counting an error.
			var frame map[string]any
			if err := conn.ReadJSON(&frame); err == nil {
				t.Errorf("unexpected frame while awaiting cancellation: %v", frame)
			}
		default:
			t.Errorf("unexpected capability call: %v", req)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/events", wsHandler)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /api/auth/login":
			mu.Lock()
			logins++
			token := fmt.Sprintf("fixture-%d", logins)
			mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: "plinth_session", Value: token, Path: "/"})
		case "POST /api/packages":
			mu.Lock()
			uploads++
			id := fmt.Sprintf("fixture-package-%d", uploads)
			mu.Unlock()
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": id, "state": "ACTIVE", "fresh_install": true})
		case "GET /api/groups":
			io.WriteString(w, `{"groups":[{"id":"fixture-admin","name":"admin"}]}`)
		case "POST /api/groups/fixture-admin/rules":
			w.WriteHeader(http.StatusCreated)
		case "GET /api/audit":
			action := r.URL.Query().Get("action")
			record(action)
			if !slices.Contains(auditActions, action) || r.URL.Query().Get("limit") != "1" {
				t.Errorf("unexpected audit query: %s", r.URL.RawQuery)
			}
			if action == auditActions[0] && tc.auditBody != "" {
				io.WriteString(w, tc.auditBody)
			} else {
				io.WriteString(w, `{"total":0}`)
			}
		case "GET /api/packages":
			record("snapshot")
			if r.URL.Query().Get("include_failed") != "1" || r.URL.Query().Get("offset") != "0" {
				t.Errorf("unexpected package query: %s", r.URL.RawQuery)
			}
			if tc.snapshotFail {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				io.WriteString(w, `{"items":[{"state":"ACTIVE"},{"state":"ACTIVE"}],"limit":200,"offset":0}`)
			}
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	server := httptest.NewServer(mux)
	defer func() {
		cancel()
		server.Close()
		connections.Wait()
	}()
	args := []string{
		"--kernel", server.URL, "--username", "fixture-admin", "--password", "fictional",
		"--tier", "ws-fanout", "--concurrency", "1", "--ws-subscribers", "1",
		"--burst-size", "1", "--duration", "2m", "--driver-zip", archive, "--keep-driver",
	}
	if tc.wsOnly {
		args = append(args, "--js-subscribers", "0")
	} else {
		args = append(args, "--js-subscribers", "1", "--sidecar-zip", archive)
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-secondCall:
	case err := <-done:
		t.Fatalf("lh0 exited before completing a burst: %v\n%s", err, output.String())
	case <-ctx.Done():
		<-done
		t.Fatalf("lh0 did not complete a burst: %v\n%s", ctx.Err(), output.String())
	}
	if err := cmd.Process.Signal(tc.signal); err != nil {
		cancel()
		<-done
		t.Fatalf("signal lh0: %v\n%s", err, output.String())
	}
	err := <-done
	var exitErr *exec.ExitError
	code := 0
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("wait for interrupted lh0: %v", err)
	}
	out := output.String()
	defer func() {
		if t.Failed() {
			t.Logf("lh0 output:\n%s", out)
		}
	}()
	if ctx.Err() != nil || code != tc.wantExit {
		t.Errorf("interrupted lh0 exited %d, want %d (context: %v)", code, tc.wantExit, ctx.Err())
	}

	wantDiagnostics := append([]string{}, auditActions...)
	if !tc.wsOnly {
		wantDiagnostics = append([]string{"sidecar"}, wantDiagnostics...)
	}
	wantDiagnostics = append(wantDiagnostics, "snapshot")
	mu.Lock()
	gotDiagnostics := append([]string{}, diagnostics...)
	mu.Unlock()
	if !slices.Equal(gotDiagnostics, wantDiagnostics) {
		t.Errorf("diagnostic requests = %q, want %q", gotDiagnostics, wantDiagnostics)
	}

	assertLine := func(label string, value int) {
		t.Helper()
		pattern := "(?m)^\\s*" + regexp.QuoteMeta(label) + "\\s*:?\\s*" + strconv.Itoa(value) + "\\s*$"
		if !regexp.MustCompile(pattern).MatchString(out) {
			t.Errorf("expected %q = %d in summary", label, value)
		}
	}
	assertLine("calls ok", 1)
	assertLine("calls fail", 0)
	assertLine("notifies observed", 1)
	assertLine("parse errors", 0)
	if !tc.wsOnly && !tc.sidecarError {
		assertLine("observed", 1)
	}
	for i, action := range auditActions {
		if i == 0 && tc.auditBody == `{}` {
			if !regexp.MustCompile("(?m)^\\s*" + regexp.QuoteMeta(action) + "\\s+<query failed>$").MatchString(out) {
				t.Error("missing failed audit diagnostic")
			}
		} else if i == 0 && tc.auditBody == `{"total":1}` {
			assertLine(action, 1)
		} else {
			assertLine(action, 0)
		}
	}
	if !tc.snapshotFail {
		assertLine("ACTIVE", 2)
		assertLine("INSTALL_FAILED", 0)
	}
}

// Stall a PostgreSQL startup handshake after the client sends its startup
// packet. SIGTERM must cancel the LISTEN setup, close that socket and unwind
// the fresh driver, rather than waiting for the 30-second startup deadline.
func TestInterruptedPostgresStartup(t *testing.T) {
	lh0 := buildLH0(t)
	archive := filepath.Join(t.TempDir(), "driver.zip")
	if err := os.WriteFile(archive, []byte("fictional fixture archive"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	deadline, _ := ctx.Deadline()
	_ = listener.SetDeadline(deadline)
	started := make(chan struct{})
	peerResult := make(chan error, 1)
	go func() {
		peerResult <- func() error {
			conn, err := listener.AcceptTCP()
			if err != nil {
				return err
			}
			defer conn.Close()
			_ = conn.SetDeadline(deadline)
			var size uint32
			if err := binary.Read(conn, binary.BigEndian, &size); err != nil {
				return fmt.Errorf("read PostgreSQL startup length: %w", err)
			}
			if size < 8 || size > 4096 {
				return fmt.Errorf("unexpected startup packet length %d", size)
			}
			packet := make([]byte, size-4)
			if _, err := io.ReadFull(conn, packet); err != nil {
				return fmt.Errorf("read PostgreSQL startup packet: %w", err)
			}
			if version := binary.BigEndian.Uint32(packet); version != 196608 {
				return fmt.Errorf("unexpected PostgreSQL protocol version %d", version)
			}
			close(started)
			var extra [1]byte
			n, err := conn.Read(extra[:])
			if n != 0 || !errors.Is(err, io.EOF) {
				return fmt.Errorf("expected canceled startup socket to close, read %d bytes: %v", n, err)
			}
			return nil
		}()
	}()

	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /api/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "plinth_session", Value: "fixture-session", Path: "/"})
		case "GET /api/packages":
			if r.URL.RawQuery != "limit=1" {
				t.Errorf("unexpected package query: %s", r.URL.RawQuery)
			}
			w.Header().Set("X-Plinth-Guarded-Package-Cleanup", "true")
			io.WriteString(w, `{"items":[],"limit":1,"offset":0}`)
		case "POST /api/packages":
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"fixture-driver","state":"ACTIVE","fresh_install":true}`)
		case "GET /api/groups":
			io.WriteString(w, `{"groups":[{"id":"fixture-admin","name":"admin"}]}`)
		case "POST /api/groups/fixture-admin/rules":
			w.WriteHeader(http.StatusCreated)
		case "DELETE /api/packages/fixture-driver":
			if r.URL.RawQuery != "confirm=current" || r.Header.Get("X-Plinth-Require-Current-Package") != "true" {
				t.Error("expected guarded cleanup of fresh driver")
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dsn := fmt.Sprintf("host=127.0.0.1 port=%d user=fixture dbname=fixture sslmode=disable", listener.Addr().(*net.TCPAddr).Port)
	cmd := exec.CommandContext(ctx, lh0,
		"--kernel", server.URL, "--username", "fixture-admin", "--password", "fictional",
		"--tier", "storm", "--concurrency", "1", "--subscribers", "1",
		"--driver-zip", archive, "--pg-dsn", dsn)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("lh0 exited before PostgreSQL startup: %v\n%s", err, output.String())
	case <-ctx.Done():
		<-done
		t.Fatalf("lh0 did not reach PostgreSQL startup: %v\n%s", ctx.Err(), output.String())
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		cancel()
		<-done
		t.Fatalf("signal lh0: %v", err)
	}
	err = <-done
	var exitErr *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Errorf("interrupted startup must exit 2 before the deadline: %v (context: %v)\n%s", err, ctx.Err(), output.String())
	}
	select {
	case err := <-peerResult:
		if err != nil {
			t.Error(err)
		}
	case <-ctx.Done():
		t.Error("PostgreSQL fixture connection did not finish")
	}
	if out := output.String(); !strings.Contains(out, "context canceled") || !strings.Contains(out, "uninstalled driver id=fixture-driver") {
		t.Errorf("expected cancellation and driver cleanup:\n%s", out)
	}
	want := []string{"POST /api/auth/login", "GET /api/packages?limit=1", "POST /api/packages",
		"GET /api/groups", "POST /api/groups/fixture-admin/rules", "DELETE /api/packages/fixture-driver?confirm=current"}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(requests, want) {
		t.Errorf("startup requests = %q, want %q", requests, want)
	}
}
