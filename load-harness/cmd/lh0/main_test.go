package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCLIHelperProcess(t *testing.T) {
	if os.Getenv("PLINTH_LH0_TEST_CHILD") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{os.Args[0]}, os.Args[i+1:]...)
			flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
			main()
			return
		}
	}
	t.Fatal("missing CLI argument delimiter")
}

func TestFixtureCleanupThroughCLI(t *testing.T) {
	cases := []struct {
		name          string
		fanout        bool
		missingZip    bool
		keep          bool
		failDelete    string
		sameID        bool
		failAfterSubs bool
		wantExit      int
		wantInstalls  []string
		wantDeletes   []string
		wantOutput    string
	}{
		{name: "success", wantInstalls: []string{"driver"}, wantDeletes: []string{"driver"}},
		{name: "after driver only", fanout: true, missingZip: true, wantExit: 1,
			wantInstalls: []string{"driver"}, wantDeletes: []string{"driver"}, wantOutput: "sidecar install:"},
		{name: "failed verdict", fanout: true, wantExit: 1,
			wantInstalls: []string{"driver", "sidecar"}, wantDeletes: []string{"sidecar", "driver"}, wantOutput: "packages by state"},
		{name: "failed verdict even when uninstall fails", fanout: true, failDelete: "sidecar", wantExit: 1,
			wantInstalls: []string{"driver", "sidecar"}, wantDeletes: []string{"sidecar", "driver"}, wantOutput: "sidecar uninstall failed"},
		{name: "failed setup after subscriber startup", fanout: true, failAfterSubs: true, wantExit: 1,
			wantInstalls: []string{"driver", "sidecar"}, wantDeletes: []string{"sidecar", "driver"}, wantOutput: "worker 0 login:"},
		{name: "keep both after failure", fanout: true, keep: true, wantExit: 1,
			wantInstalls: []string{"driver", "sidecar"}, wantOutput: "packages by state"},
		{name: "keep driver after success", keep: true, wantInstalls: []string{"driver"}},
		{name: "same ID cleaned once", fanout: true, sameID: true, wantExit: 1,
			wantInstalls: []string{"driver", "driver"}, wantDeletes: []string{"driver"}, wantOutput: "packages by state"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			driverZip := filepath.Join(dir, "driver.zip")
			sidecarZip := filepath.Join(dir, "sidecar.zip")
			if err := os.WriteFile(driverZip, []byte("driver fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			if !tc.missingZip {
				if err := os.WriteFile(sidecarZip, []byte("sidecar fixture"), 0600); err != nil {
					t.Fatal(err)
				}
			}

			var mu sync.Mutex
			var installs, deletes []string
			var logins int
			unsubscribed := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
					mu.Lock()
					logins++
					fail := tc.failAfterSubs && logins == 3
					mu.Unlock()
					if fail {
						http.Error(w, "test worker rejected", http.StatusUnauthorized)
						return
					}
					http.SetCookie(w, &http.Cookie{Name: "plinth_session", Value: "fake-session", Path: "/"})
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodPost && r.URL.Path == "/api/packages":
					fixture, header, err := r.FormFile("package")
					if err != nil {
						t.Errorf("parse fake fixture: %v", err)
						http.Error(w, "bad fixture", http.StatusBadRequest)
						return
					}
					defer fixture.Close()
					if r.MultipartForm != nil {
						defer r.MultipartForm.RemoveAll()
					}
					id := strings.TrimSuffix(header.Filename, ".zip")
					if tc.sameID {
						id = "driver"
					}
					mu.Lock()
					installs = append(installs, id)
					mu.Unlock()
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "state": "ready"})
				case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/packages/"):
					id := strings.TrimPrefix(r.URL.Path, "/api/packages/")
					if r.URL.Query().Get("confirm") != "true" {
						t.Errorf("DELETE %q missing confirmation", id)
					}
					mu.Lock()
					deletes = append(deletes, id)
					mu.Unlock()
					if id == tc.failDelete {
						http.Error(w, "test cleanup failure", http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodGet && r.URL.Path == "/api/groups":
					_, _ = w.Write([]byte(`{"groups":[{"id":"test-admin","name":"admin"}]}`))
				case r.Method == http.MethodPost && r.URL.Path == "/api/groups/test-admin/rules":
					w.WriteHeader(http.StatusCreated)
				case r.Method == http.MethodGet && r.URL.Path == "/api/audit":
					_, _ = w.Write([]byte(`{"total":0}`))
				case r.Method == http.MethodGet && r.URL.Path == "/api/packages":
					_, _ = w.Write([]byte(`{"packages":[{"state":"ready"}]}`))
				case r.URL.Path == "/ws/events":
					serveTestSocket(t, w, r, unsubscribed)
				default:
					t.Errorf("unexpected mock request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			args := []string{"-test.run=^TestCLIHelperProcess$", "--", "--kernel=" + server.URL,
				"--username=test-user", "--password=test-password", "--concurrency=1",
				"--duration=50ms", "--driver-zip=" + driverZip}
			if tc.fanout {
				args = append(args, "--tier=ws-fanout", "--ws-subscribers=1", "--js-subscribers=1", "--sidecar-zip="+sidecarZip)
			}
			if tc.keep {
				args = append(args, "--keep-driver")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], args...)
			cmd.Env = append(os.Environ(), "PLINTH_LH0_TEST_CHILD=1")
			output, err := cmd.CombinedOutput()
			gotExit := 0
			if err != nil {
				var ee *exec.ExitError
				if !errors.As(err, &ee) || ctx.Err() != nil {
					t.Fatalf("CLI subprocess: %v (context: %v)\n%s", err, ctx.Err(), output)
				}
				gotExit = ee.ExitCode()
			}
			if gotExit != tc.wantExit {
				t.Errorf("exit = %d, want %d\n%s", gotExit, tc.wantExit, output)
			}
			if !strings.Contains(string(output), tc.wantOutput) {
				t.Errorf("output missing %q\n%s", tc.wantOutput, output)
			}
			if tc.failAfterSubs {
				select {
				case <-unsubscribed:
				case <-time.After(time.Second):
					t.Error("started subscriber did not send unsubscribe during setup unwind")
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(installs, tc.wantInstalls) || !reflect.DeepEqual(deletes, tc.wantDeletes) {
				t.Errorf("installs %v, deletes %v; want installs %v, deletes %v\n%s",
					installs, deletes, tc.wantInstalls, tc.wantDeletes, output)
			}
		})
	}
}

func serveTestSocket(t *testing.T, w http.ResponseWriter, r *http.Request, unsubscribed chan<- struct{}) {
	t.Helper()
	upgrader := websocket.Upgrader{}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		t.Errorf("upgrade fake socket: %v", err)
		return
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var auth map[string]any
	if err := conn.ReadJSON(&auth); err != nil || auth["type"] != "auth" {
		t.Errorf("mock expected auth: %v (%v)", auth["type"], err)
		return
	}
	if err := conn.WriteJSON(map[string]any{"type": "connected"}); err != nil {
		t.Errorf("mock auth response: %v", err)
		return
	}
	for {
		var f map[string]any
		if err := conn.ReadJSON(&f); err != nil {
			return
		}
		var response map[string]any
		switch f["type"] {
		case "subscribe":
			response = map[string]any{"type": "subscribed", "channels": f["channels"]}
		case "unsubscribe":
			unsubscribed <- struct{}{}
			return
		case "call":
			// Emit nothing: fanout reaches its ordinary verdict path with a
			// deterministic failed verdict, rather than a setup error.
			response = map[string]any{"type": "call_result", "id": f["id"],
				"value": map[string]any{"emitted": 0, "observed": 0}}
		default:
			t.Errorf("unexpected mock frame type %v", f["type"])
			return
		}
		if err := conn.WriteJSON(response); err != nil {
			return
		}
	}
}
