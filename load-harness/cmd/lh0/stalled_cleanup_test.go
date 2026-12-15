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

	"github.com/gobha-me/plinth/load-harness/internal/wssub"
)

func TestStalledShutdownHelperProcess(t *testing.T) {
	if os.Getenv("PLINTH_STALLED_SHUTDOWN_TEST_CHILD") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{os.Args[0]}, os.Args[i+1:]...)
			flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
			os.Exit(runWithWSCloser(func(*wssub.Subscriber) {
				// Simulate close that cannot return (a peer write or
				// dependency reconnect). The real CLI must still
				// attempt fixture removal and return the setup status.
				<-make(chan struct{})
			}))
		}
	}
	t.Fatal("missing CLI argument delimiter")
}

func TestStalledSubscriberShutdownDoesNotSkipFixtureCleanup(t *testing.T) {
	var mu sync.Mutex
	var installs, deletes []string
	var logins int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			mu.Lock()
			logins++
			fail := logins == 3 // admin and subscriber succeeded; worker fails.
			mu.Unlock()
			if fail {
				http.Error(w, "test worker rejected", http.StatusUnauthorized)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "plinth_session", Value: "fake-session", Path: "/"})
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/packages":
			f, header, err := r.FormFile("package")
			if err != nil {
				t.Errorf("parse test fixture: %v", err)
				http.Error(w, "bad fixture", http.StatusBadRequest)
				return
			}
			defer r.MultipartForm.RemoveAll()
			defer f.Close()
			id := strings.TrimSuffix(header.Filename, ".zip")
			mu.Lock()
			installs = append(installs, id)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
		case r.Method == http.MethodGet && r.URL.Path == "/api/groups":
			_, _ = w.Write([]byte(`{"groups":[{"id":"test-admin","name":"admin"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/groups/test-admin/rules":
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/ws/events":
			serveTestSocket(t, w, r, make(chan struct{}, 1))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/packages/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/packages/")
			if r.URL.Query().Get("confirm") != "true" {
				t.Errorf("DELETE %q missing confirmation", id)
			}
			mu.Lock()
			deletes = append(deletes, id)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	driverZip := filepath.Join(dir, "driver.zip")
	sidecarZip := filepath.Join(dir, "sidecar.zip")
	for _, fixture := range []string{driverZip, sidecarZip} {
		if err := os.WriteFile(fixture, []byte("test fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	args := []string{"-test.run=^TestStalledShutdownHelperProcess$", "--", "--kernel=" + server.URL,
		"--username=test-user", "--password=test-password", "--concurrency=1",
		"--tier=ws-fanout", "--ws-subscribers=1", "--js-subscribers=1",
		"--driver-zip=" + driverZip, "--sidecar-zip=" + sidecarZip}
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), "PLINTH_STALLED_SHUTDOWN_TEST_CHILD=1")
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("want setup exit 1, got %v (context: %v)\n%s", err, ctx.Err(), output)
	}
	if !strings.Contains(string(output), "worker 0 login:") ||
		!strings.Contains(string(output), "subscriber shutdown timed out") {
		t.Errorf("missing setup/teardown diagnostics\n%s", output)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(installs, []string{"driver", "sidecar"}) ||
		!reflect.DeepEqual(deletes, []string{"sidecar", "driver"}) {
		t.Errorf("installs %v, deletes %v; want both acquired fixtures removed in reverse order", installs, deletes)
	}
}
