package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStartupCleanupAfterShortSidecarInstallResponse(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	var (
		archiveDir = t.TempDir()
		driverZip  = filepath.Join(archiveDir, "driver.zip")
		sidecarZip = filepath.Join(archiveDir, "sidecar.zip")
	)
	for _, path := range []string{driverZip, sidecarZip} {
		if err := os.WriteFile(path, []byte("fictional archive"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name        string
		keepDriver  bool
		wantDeletes []string
	}{
		{
			name: "delete-sidecar-before-driver",
			wantDeletes: []string{
				"DELETE /api/packages/sidecar-id?confirm=true",
				"DELETE /api/packages/driver-id?confirm=true",
			},
		},
		{name: "keep-driver-and-sidecar", keepDriver: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()

				request := r.Method + " " + r.URL.RequestURI()
				switch request {
				case "POST /api/auth/login":
					requests = append(requests, request)
					http.SetCookie(w, &http.Cookie{Name: "plinth_session", Value: "fixture-session", Path: "/"})
				case "POST /api/packages":
					file, header, err := r.FormFile("package")
					if err != nil {
						t.Errorf("read fixture upload: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					defer file.Close()
					requests = append(requests, request+" "+header.Filename)
					w.Header().Set("Content-Type", "application/json")
					switch header.Filename {
					case "driver.zip":
						w.WriteHeader(http.StatusCreated)
						io.WriteString(w, `{"id":"driver-id","state":"ACTIVE"}`)
					case "sidecar.zip":
						const body = `{"id":"sidecar-id","state":"ACTIVE"}`
						// Send the committed ID in a complete record, then end the response early.
						w.Header().Set("Content-Length", strconv.Itoa(len(body)+1))
						w.WriteHeader(http.StatusCreated)
						io.WriteString(w, body)
					default:
						t.Errorf("unexpected fixture upload %q", header.Filename)
						w.WriteHeader(http.StatusBadRequest)
					}
				case "DELETE /api/packages/sidecar-id?confirm=true", "DELETE /api/packages/driver-id?confirm=true":
					requests = append(requests, request)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s", request)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestLH0Subprocess$", "--",
				"--kernel", server.URL, "--username", "fixture-admin", "--password", "fictional",
				"--tier", "ws-fanout", "--js-subscribers", "1", "--driver-zip", driverZip,
				"--sidecar-zip", sidecarZip, "--keep-driver="+strconv.FormatBool(tc.keepDriver))
			cmd.Env = []string{"PLINTH_TEST_LH0_SUBPROCESS=1"}
			output, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() <= 0 {
				t.Fatalf("lh0 should exit with a startup failure: %v\n%s", err, output)
			}
			if !strings.Contains(string(output), "sidecar install: install: read response body: unexpected EOF") {
				t.Fatalf("lh0 should report the short sidecar response, got:\n%s", output)
			}

			want := append([]string{"POST /api/auth/login", "POST /api/packages driver.zip", "POST /api/packages sidecar.zip"}, tc.wantDeletes...)
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(requests, want) {
				t.Errorf("startup requests = %q, want %q\n%s", requests, want, output)
			}
		})
	}
}

func TestLH0Subprocess(t *testing.T) {
	if os.Getenv("PLINTH_TEST_LH0_SUBPROCESS") != "1" {
		return
	}
	os.Args = append(os.Args[:1], flag.Args()...)
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	main()
}
