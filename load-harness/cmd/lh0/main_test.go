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

func TestPackageCleanupAfterStartupFailure(t *testing.T) {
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

	type installResponse struct {
		status int
		body   string
		short  bool
	}
	const (
		freshDriver   = `{"id":"driver-id","state":"ACTIVE","fresh_install":true}`
		upgradeDriver = `{"id":"driver-id","state":"ACTIVE","fresh_install":false}`
		legacyDriver  = `{"id":"driver-id","state":"ACTIVE"}`
		shortError    = "sidecar install: install: read response body: unexpected EOF"
		statusError   = "sidecar install: install: status=500"
	)
	shortFreshSidecar := installResponse{
		status: http.StatusCreated,
		body:   `{"id":"sidecar-id","state":"ACTIVE","fresh_install":true}`,
		short:  true,
	}

	for _, tc := range []struct {
		name             string
		driverBody       string
		sidecar          installResponse
		keepDriver       bool
		legacyKernel     bool
		sidecarConflict  bool
		sidecarBusyOnce  bool
		groupLookupFails bool
		wantError        string
		wantDeletes      []string
	}{
		{
			name:        "delete-fresh-sidecar-before-fresh-driver",
			driverBody:  freshDriver,
			sidecar:     shortFreshSidecar,
			wantError:   shortError,
			wantDeletes: []string{"sidecar-id", "driver-id"},
		},
		{
			name:         "keep-driver-and-sidecar",
			driverBody:   freshDriver,
			sidecar:      shortFreshSidecar,
			keepDriver:   true,
			legacyKernel: true,
			wantError:    shortError,
		},
		{
			name:         "reject-incompatible-kernel-before-upload",
			legacyKernel: true,
			wantError:    "kernel lacks guarded package cleanup support; use a compatible kernel or pass --keep-driver",
		},
		{
			name:        "preserve-upgraded-driver",
			driverBody:  upgradeDriver,
			sidecar:     shortFreshSidecar,
			wantError:   shortError,
			wantDeletes: []string{"sidecar-id"},
		},
		{
			name:       "preserve-upgraded-sidecar-and-legacy-driver",
			driverBody: legacyDriver,
			sidecar: installResponse{
				status: http.StatusCreated,
				body:   `{"id":"sidecar-id","state":"ACTIVE","fresh_install":false}`,
				short:  true,
			},
			wantError: shortError,
		},
		{
			name:       "preserve-legacy-sidecar",
			driverBody: freshDriver,
			sidecar: installResponse{
				status: http.StatusCreated,
				body:   `{"id":"sidecar-id","state":"ACTIVE"}`,
				short:  true,
			},
			wantError:   shortError,
			wantDeletes: []string{"driver-id"},
		},
		{
			name:       "unwind-committed-failure-and-continue-after-conflict",
			driverBody: freshDriver,
			sidecar: installResponse{
				status: http.StatusInternalServerError,
				body:   `{"id":"sidecar-id","state":"ACTIVE","failed_at_stage":"ACTIVE","fresh_install":true}`,
			},
			sidecarConflict: true,
			wantError:       statusError,
			wantDeletes:     []string{"sidecar-id", "driver-id"},
		},
		{
			name:       "preserve-uncommitted-sidecar",
			driverBody: freshDriver,
			sidecar: installResponse{
				status: http.StatusInternalServerError,
				body:   `{"id":"sidecar-id","state":"INSTALL_FAILED","fresh_install":true}`,
			},
			wantError:   statusError,
			wantDeletes: []string{"driver-id"},
		},
		{
			name:            "retry-busy-sidecar-before-driver-cleanup",
			driverBody:      freshDriver,
			sidecar:         shortFreshSidecar,
			sidecarBusyOnce: true,
			wantError:       shortError,
			wantDeletes:     []string{"sidecar-id", "sidecar-id", "driver-id"},
		},
		{
			name:       "unwind-both-fresh-installs-after-later-setup-failure",
			driverBody: freshDriver,
			sidecar: installResponse{
				status: http.StatusCreated,
				body:   `{"id":"sidecar-id","state":"ACTIVE","fresh_install":true}`,
			},
			groupLookupFails: true,
			wantError:        "ws-fanout: groups list: status=503",
			wantDeletes:      []string{"sidecar-id", "driver-id"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			var sidecarDeleteAttempts int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()

				request := r.Method + " " + r.URL.RequestURI()
				switch request {
				case "POST /api/auth/login":
					requests = append(requests, request)
					http.SetCookie(w, &http.Cookie{Name: "plinth_session", Value: "fixture-session", Path: "/"})
				case "GET /api/packages?limit=1":
					requests = append(requests, request)
					if r.Header.Get("Cache-Control") != "no-cache" || r.Header.Get("Origin") != "http://"+r.Host {
						t.Error("compatibility probe must be fresh and originate from the kernel URL")
					}
					if !tc.legacyKernel {
						w.Header().Set("X-Plinth-Guarded-Package-Cleanup", "true")
					}
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"items":[],"limit":1,"offset":0}`)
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
						io.WriteString(w, tc.driverBody)
					case "sidecar.zip":
						if tc.sidecar.short {
							// Send a complete record, then end the response early.
							w.Header().Set("Content-Length", strconv.Itoa(len(tc.sidecar.body)+1))
						}
						w.WriteHeader(tc.sidecar.status)
						io.WriteString(w, tc.sidecar.body)
					default:
						t.Errorf("unexpected fixture upload %q", header.Filename)
						w.WriteHeader(http.StatusBadRequest)
					}
				case "DELETE /api/packages/sidecar-id?confirm=current", "DELETE /api/packages/driver-id?confirm=current":
					requests = append(requests, request)
					if guard := r.Header.Get("X-Plinth-Require-Current-Package"); guard != "true" {
						t.Errorf("%s current-package guard = %q, want true", request, guard)
					}
					if r.URL.Path == "/api/packages/sidecar-id" {
						sidecarDeleteAttempts++
						if tc.sidecarBusyOnce && sidecarDeleteAttempts == 1 {
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusConflict)
							io.WriteString(w, `{"error":{"code":"in-flight-operation"}}`)
							return
						}
						if tc.sidecarConflict {
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusConflict)
							io.WriteString(w, `{"error":{"code":"invalid-state-transition"}}`)
							return
						}
					}
					w.WriteHeader(http.StatusNoContent)
				case "GET /api/groups":
					requests = append(requests, request)
					if !tc.groupLookupFails {
						t.Errorf("unexpected request %s", request)
					}
					w.WriteHeader(http.StatusServiceUnavailable)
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
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
				t.Fatalf("lh0 should exit with startup failure code 2: %v\n%s", err, output)
			}
			if !strings.Contains(string(output), tc.wantError) {
				t.Fatalf("lh0 should report %q, got:\n%s", tc.wantError, output)
			}
			if tc.sidecarConflict && !strings.Contains(string(output), "sidecar uninstall failed (non-fatal): uninstall: status=409") {
				t.Errorf("lh0 should report the sidecar cleanup conflict, got:\n%s", output)
			}

			want := []string{"POST /api/auth/login"}
			if !tc.keepDriver {
				want = append(want, "GET /api/packages?limit=1")
			}
			if !tc.legacyKernel || tc.keepDriver {
				want = append(want, "POST /api/packages driver.zip", "POST /api/packages sidecar.zip")
			}
			if tc.groupLookupFails {
				want = append(want, "GET /api/groups")
			}
			for _, id := range tc.wantDeletes {
				want = append(want, "DELETE /api/packages/"+id+"?confirm=current")
			}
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
