package httpclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func archiveFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.zip")
	if err := os.WriteFile(path, []byte("fake ZIP\x00bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoginAndIndependentCookieJars(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/login":
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("login method/content-type = %s/%s", r.Method, r.Header.Get("Content-Type"))
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body["password"] != "fictional \"pass\" & 雪" {
				t.Errorf("password did not round-trip: %q", body["password"])
			}
			http.SetCookie(w, &http.Cookie{Name: "unrelated", Value: "ignored", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "plinth_session", Value: "fixture-" + body["username"], Path: "/"})
		case "/api/packages":
			cookie, err := r.Cookie("plinth_session")
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprintf(w, `{"items":[{"id":%q}]}`, cookie.Value)
		default:
			t.Errorf("unexpected route %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	names := []string{"alice", "bob"}
	clients := make(map[string]*Client, len(names))
	base := mustURL(t, server.URL)
	for _, name := range names {
		client, err := New(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		if len(client.http.Jar.Cookies(base)) != 0 || client.SessionTok != "" {
			t.Fatalf("new client for %s inherited authentication", name)
		}
		if err := client.Login(name, "fictional \"pass\" & 雪"); err != nil {
			t.Fatalf("login for %s: %v", name, err)
		}
		clients[name] = client
	}

	for _, name := range names {
		client := clients[name]
		if client.SessionTok != "fixture-"+name {
			t.Fatalf("session token for %s = %q", name, client.SessionTok)
		}
		packages, err := client.ListPackages()
		if err != nil || len(packages) != 1 || packages[0]["id"] != "fixture-"+name {
			t.Fatalf("cookie round-trip for %s: packages=%v error=%v", name, packages, err)
		}
	}
}

func TestLoginRejectsFailureAndMissingSession(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		cookie string
		errMsg string
	}{
		{"unauthorized-with-session", http.StatusUnauthorized, "plinth_session", "status=401"},
		{"ok-without-session", http.StatusOK, "other", "no plinth_session cookie"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				http.SetCookie(w, &http.Cookie{Name: tc.cookie, Value: "fixture", Path: "/"})
				w.WriteHeader(tc.status)
				io.WriteString(w, "fictional login failure")
			})
			if err := client.Login("fixture", "fictional"); err == nil || !strings.Contains(err.Error(), tc.errMsg) {
				t.Fatalf("login error = %v, want it to contain %q", err, tc.errMsg)
			}
			if client.SessionTok != "" {
				t.Fatalf("failed login set session %q", client.SessionTok)
			}
		})
	}
}

func TestInstallPackageMultipartAndStatuses(t *testing.T) {
	path := archiveFixture(t)
	for _, status := range []int{
		http.StatusOK,
		http.StatusCreated,
		http.StatusAccepted,
		http.StatusMultipleChoices,
		http.StatusBadRequest,
		http.StatusInternalServerError,
	} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/packages" || r.URL.RawQuery != "" {
					t.Errorf("install request = %s %s", r.Method, r.URL)
				}
				if err := r.ParseMultipartForm(1024); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				defer r.MultipartForm.RemoveAll()
				if files := r.MultipartForm.File; len(files) != 1 || len(files["package"]) != 1 {
					t.Error("multipart request must contain exactly one file in the package field")
				}
				file, header, err := r.FormFile("package")
				if err != nil {
					t.Error(err)
					return
				}
				defer file.Close()
				// The multipart parser strips directory components from header.Filename.
				_, params, err := mime.ParseMediaType(header.Header.Get("Content-Disposition"))
				if err != nil || params["filename"] != "fixture.zip" {
					t.Errorf("multipart filename parameter = %q, want fixture.zip, error=%v", params["filename"], err)
				}
				content, err := io.ReadAll(file)
				if err != nil || string(content) != "fake ZIP\x00bytes" {
					t.Errorf("multipart bytes=%q error=%v", content, err)
				}
				w.WriteHeader(status)
				io.WriteString(w, `{"id":"fixture-id","state":"ready"}`)
			})
			result, err := client.InstallPackage(path)
			if result["id"] != "fixture-id" || result["state"] != "ready" {
				t.Fatalf("parsed install result = %v", result)
			}
			wantError := status != http.StatusOK && status != http.StatusCreated
			if (err != nil) != wantError {
				t.Fatalf("install status %d error=%v, want error=%t", status, err, wantError)
			}
		})
	}
}

func TestInstallPackageSuccessResponseValidation(t *testing.T) {
	path := archiveFixture(t)
	for _, status := range []int{http.StatusOK, http.StatusCreated} {
		for _, tc := range []struct {
			name            string
			body            string
			shortBody       bool
			rejectCreated   bool
			wantResult      map[string]any
			wantReadErrorID string
			wantFresh       bool
		}{
			{
				name:       "record-with-surrounding-whitespace",
				body:       " \n{\"id\":\"fixture-id\",\"state\":\"ACTIVE\"}\t",
				wantResult: map[string]any{"id": "fixture-id", "state": "ACTIVE"},
			},
			{name: "missing-id", body: "{}", rejectCreated: true, wantResult: map[string]any{}},
			{
				name:          "blank-id",
				body:          `{"id":" \t"}`,
				rejectCreated: true,
				wantResult:    map[string]any{"id": " \t"},
			},
			{
				name:          "numeric-id",
				body:          `{"id":17}`,
				rejectCreated: true,
				wantResult:    map[string]any{"id": float64(17)},
			},
			{name: "malformed-json", body: `{"id":`},
			{name: "empty-body"},
			{name: "array-instead-of-object", body: `[]`},
			{name: "null-instead-of-object", body: `null`},
			{name: "scalar-instead-of-object", body: `"fixture-id"`},
			{name: "multiple-json-values", body: "{\"id\":\"fixture-id\"}\n{}"},
			{
				name:            "short-fresh-install-record",
				body:            `{"id":"fixture-id","state":"ACTIVE","fresh_install":true}`,
				shortBody:       true,
				wantReadErrorID: "fixture-id",
				wantFresh:       true,
			},
			{
				name:            "short-upgrade-record",
				body:            `{"id":"fixture-id","state":"ACTIVE","fresh_install":false}`,
				shortBody:       true,
				wantReadErrorID: "fixture-id",
			},
			{
				name:            "short-legacy-record",
				body:            `{"id":"fixture-id","state":"ACTIVE"}`,
				shortBody:       true,
				wantReadErrorID: "fixture-id",
			},
			{
				name:            "short-record-with-string-ownership",
				body:            `{"id":"fixture-id","state":"ACTIVE","fresh_install":"true"}`,
				shortBody:       true,
				wantReadErrorID: "fixture-id",
			},
			{
				name:      "short-record-without-id",
				body:      `{"state":"ACTIVE","fresh_install":true}`,
				shortBody: true,
			},
			{
				name:      "short-unfinished-record",
				body:      `{"id":"fixture-id","fresh_install":true`,
				shortBody: true,
			},
		} {
			t.Run(fmt.Sprintf("%d/%s", status, tc.name), func(t *testing.T) {
				client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if tc.shortBody {
						// The bytes sent form valid JSON, but the HTTP body ends early.
						w.Header().Set("Content-Length", fmt.Sprint(len(tc.body)+1))
					}
					w.WriteHeader(status)
					io.WriteString(w, tc.body)
				})
				result, err := client.InstallPackage(path)
				if tc.wantResult != nil && !(status == http.StatusCreated && tc.rejectCreated) {
					if err != nil || !reflect.DeepEqual(result, tc.wantResult) {
						t.Fatalf("InstallPackage() = (%#v, %v), want (%#v, nil)", result, err, tc.wantResult)
					}
					return
				}
				if result != nil || err == nil {
					t.Fatalf("InstallPackage() = (%#v, %v), want (nil, error)", result, err)
				}
				if !tc.shortBody {
					return
				}
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("InstallPackage() error = %v, want wrapped unexpected EOF", err)
				}
				var readErr *InstallResponseReadError
				hasInstallRecord := errors.As(err, &readErr)
				if status == http.StatusCreated && tc.wantReadErrorID != "" {
					if !hasInstallRecord || readErr.PackageID != tc.wantReadErrorID || readErr.FreshInstall != tc.wantFresh {
						t.Fatalf("InstallPackage() read error = %#v, want package ID %q and fresh_install=%t", readErr, tc.wantReadErrorID, tc.wantFresh)
					}
				} else if hasInstallRecord {
					t.Fatalf("InstallPackage() read error unexpectedly supplies a record for HTTP %d: %#v", status, readErr)
				}
			})
		}
	}
}

func TestInstallPackagePreservesCommittedFailure(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"id":"fixture-id","state":"ACTIVE","failed_at_stage":"ACTIVE","fresh_install":true}`)
	})

	result, err := client.InstallPackage(archiveFixture(t))
	if err == nil || !strings.Contains(err.Error(), "status=500") {
		t.Fatalf("InstallPackage() error = %v, want HTTP 500", err)
	}
	if result["id"] != "fixture-id" || result["state"] != "ACTIVE" || result["fresh_install"] != true {
		t.Fatalf("InstallPackage() result = %#v, want the committed package ID, ACTIVE state, and fresh ownership", result)
	}
}

func TestInstallPackageResponseReadErrors(t *testing.T) {
	path := archiveFixture(t)
	readErr := errors.New("fixture response read failure")
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantStatus string
		wantResult map[string]any
	}{
		{name: "success-status-with-partial-json", status: http.StatusOK, body: `{"id":`},
		{
			name:       "http-error-with-complete-json",
			status:     http.StatusConflict,
			body:       `{"kind":"VERSION_NOT_NEWER"}`,
			wantStatus: "status=409",
			wantResult: map[string]any{"kind": "VERSION_NOT_NEWER"},
		},
		{
			name:       "http-error-with-partial-json",
			status:     http.StatusBadGateway,
			body:       `{"message":`,
			wantStatus: "status=502",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := New("http://fixture.invalid")
			if err != nil {
				t.Fatal(err)
			}
			body := &trackedBody{Reader: io.MultiReader(strings.NewReader(tc.body), iotest.ErrReader(readErr))}
			client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Body: body}, nil
			})

			result, err := client.InstallPackage(path)
			if !body.closed {
				t.Error("response body was not closed before returning")
			}
			if !reflect.DeepEqual(result, tc.wantResult) {
				t.Errorf("InstallPackage() result = %#v, want %#v", result, tc.wantResult)
			}
			if tc.wantStatus != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantStatus) || !strings.Contains(err.Error(), tc.body) {
					t.Errorf("InstallPackage() error = %v, want %s and body %q", err, tc.wantStatus, tc.body)
				}
			} else if !errors.Is(err, readErr) {
				t.Errorf("InstallPackage() error = %v, want wrapped %v", err, readErr)
			}
		})
	}
}

func TestInstallPackageRejectsUnreadableInput(t *testing.T) {
	client, err := New("http://unused.invalid")
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		err := fmt.Errorf("unexpected HTTP request for unreadable archive: %s %s", req.Method, req.URL)
		t.Error(err)
		return nil, err
	})
	for _, tc := range []struct {
		path string
		op   string
	}{
		{path: filepath.Join(t.TempDir(), "absent.zip"), op: "open"},
		{path: t.TempDir(), op: "read"},
	} {
		_, err := client.InstallPackage(tc.path)
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) || pathErr.Path != tc.path || pathErr.Op != tc.op {
			t.Fatalf("install error = %v, want filesystem %s error for %q", err, tc.op, tc.path)
		}
		if tc.op == "open" && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("install error = %v, want missing file error for %q", err, tc.path)
		}
	}
}

func TestReadEndpointsDecodeAndRejectMalformedJSON(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		envelope string
	}{
		{endpoint: "packages", envelope: "items"},
		{endpoint: "groups", envelope: "groups"},
	} {
		for _, body := range []string{`{"` + tc.envelope + `":[{"id":"fixture-id","name":"fixture"}]}`, `not JSON`} {
			t.Run(tc.endpoint+"/"+body, func(t *testing.T) {
				client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet || r.URL.Path != "/api/"+tc.endpoint {
						t.Errorf("list request = %s %s", r.Method, r.URL)
					}
					io.WriteString(w, body)
				})
				var result []map[string]any
				var err error
				if tc.endpoint == "packages" {
					result, err = client.ListPackages()
				} else {
					result, err = client.ListGroups()
				}
				if body == "not JSON" {
					if err == nil {
						t.Fatal("malformed response accepted")
					}
				} else if err != nil || !reflect.DeepEqual(result, []map[string]any{{"id": "fixture-id", "name": "fixture"}}) {
					t.Fatalf("decoded rows=%v error=%v", result, err)
				}
			})
		}
	}
}

func TestListPackagesPagination(t *testing.T) {
	type page struct {
		offset string
		body   string
	}
	first := page{"0", `{"items":[{"id":"first","state":"ACTIVE"},{"id":"second","state":"INSTALL_FAILED"}],"limit":2,"offset":0}`}
	firstItems := []map[string]any{{"id": "first", "state": "ACTIVE"}, {"id": "second", "state": "INSTALL_FAILED"}}
	for _, tc := range []struct {
		name      string
		pages     []page
		want      []map[string]any
		wantError string
	}{
		{
			name: "accumulate-in-order-until-short-page",
			pages: []page{
				first,
				{"2", `{"items":[{"id":"third","state":"SUPERSEDED"},{"id":"fourth","state":"ACTIVE"}],"limit":2,"offset":2}`},
				{"4", `{"items":[{"id":"fifth","state":"ACTIVE"}],"limit":2,"offset":4}`},
			},
			want: []map[string]any{firstItems[0], firstItems[1], {"id": "third", "state": "SUPERSEDED"}, {"id": "fourth", "state": "ACTIVE"}, {"id": "fifth", "state": "ACTIVE"}},
		},
		{
			name:  "empty-final-page-after-full-page",
			pages: []page{first, {"2", `{"items":[],"limit":2,"offset":2}`}},
			want:  firstItems,
		},
		{
			name:      "reject-repeated-offset",
			pages:     []page{first, {"2", `{"items":[{"id":"first"}],"limit":2,"offset":0}`}},
			wantError: "response did not confirm offset 2",
		},
		{
			name:      "reject-missing-later-offset",
			pages:     []page{first, {"2", `{"items":[],"limit":2}`}},
			wantError: "response did not confirm offset 2",
		},
		{
			name:      "reject-initial-offset-mismatch",
			pages:     []page{{"0", `{"items":[],"limit":2,"offset":1}`}},
			wantError: "response did not confirm offset 0",
		},
		{
			name:      "reject-oversized-page",
			pages:     []page{{"0", `{"items":[{"id":"first"},{"id":"second"}],"limit":1,"offset":0}`}},
			wantError: "invalid page at offset 0",
		},
		{
			name:      "reject-zero-limit",
			pages:     []page{{"0", `{"items":[],"limit":0,"offset":0}`}},
			wantError: "invalid page at offset 0",
		},
		{
			name:      "reject-limit-above-kernel-maximum",
			pages:     []page{{"0", `{"items":[],"limit":201,"offset":0}`}},
			wantError: "invalid page at offset 0",
		},
		{
			name:      "reject-missing-items",
			pages:     []page{{"0", `{"limit":2,"offset":0}`}},
			wantError: "invalid page at offset 0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := New("http://fixture.invalid")
			if err != nil {
				t.Fatal(err)
			}
			var bodies []*trackedBody
			client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if len(bodies) >= len(tc.pages) {
					t.Errorf("unexpected extra package-list request: %s", r.URL)
					return nil, errors.New("unexpected extra page")
				}
				if len(bodies) > 0 && !bodies[len(bodies)-1].closed {
					t.Error("previous page body must close before requesting another page")
				}
				page := tc.pages[len(bodies)]
				wantQuery := url.Values{"include_failed": {"1"}, "limit": {"200"}, "offset": {page.offset}}
				if r.Method != http.MethodGet || r.URL.Path != "/api/packages" || !reflect.DeepEqual(r.URL.Query(), wantQuery) {
					t.Errorf("package-list request = %s %s, want GET /api/packages?%s", r.Method, r.URL, wantQuery.Encode())
				}
				body := &trackedBody{Reader: strings.NewReader(page.body)}
				bodies = append(bodies, body)
				return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
			})
			got, err := client.ListPackages()
			if tc.wantError != "" {
				if got != nil || err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Errorf("ListPackages() = (%v, %v), want nil and error containing %q", got, err, tc.wantError)
				}
			} else if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ListPackages() = (%v, %v), want (%v, nil)", got, err, tc.want)
			}
			if len(bodies) != len(tc.pages) {
				t.Errorf("list requests = %d, want %d", len(bodies), len(tc.pages))
			}
			for i, body := range bodies {
				if !body.closed {
					t.Errorf("page %d body was not closed", i)
				}
			}
		})
	}
}

func TestFindGroupByName(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"matches-later", `{"groups":[{"name":"other","id":"other-id"},{"name":"admin","id":"admin-id"}]}`, "admin-id"},
		{"empty", `{"groups":[]}`, ""},
		{"non-string-name", `{"groups":[{"name":7,"id":"id"}]}`, ""},
		{"missing-id", `{"groups":[{"name":"admin"}]}`, ""},
		{"empty-id", `{"groups":[{"name":"admin","id":""}]}`, ""},
		{"non-string-id", `{"groups":[{"name":"admin","id":42}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, tc.body) })
			got, err := client.FindGroupByName("admin")
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("group ID=%q error=%v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestAuditCountEncodesActionAndRejectsMalformedJSON(t *testing.T) {
	action := "fixture.event + &limit=999/雪?"
	runStart := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	for _, body := range []string{`{"total":37}`, `not JSON`} {
		client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			query := r.URL.Query()
			if r.Method != http.MethodGet || r.URL.Path != "/api/audit" || query.Get("action") != action || query.Get("limit") != "1" || len(query) != 2 {
				t.Errorf("audit request = %s %s", r.Method, r.URL)
			}
			io.WriteString(w, body)
		})
		got, err := client.QueryAuditCount(action, runStart)
		if body == "not JSON" {
			if err == nil {
				t.Fatal("malformed audit response accepted")
			}
		} else if err != nil || got != 37 {
			t.Fatalf("audit count=%d error=%v", got, err)
		}
	}
}

func TestUninstallAndGrantRuleStatusBoundaries(t *testing.T) {
	for _, status := range []int{200, 204, 299, 300, 400, 409, 500} {
		for _, method := range []string{"uninstall", "uninstall-current", "grant"} {
			t.Run(fmt.Sprintf("%s/%d", method, status), func(t *testing.T) {
				client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
					if method != "grant" {
						confirmation, guard := "confirm=true", ""
						if method == "uninstall-current" {
							confirmation, guard = "confirm=current", "true"
						}
						if r.Method != http.MethodDelete || r.URL.Path != "/api/packages/fixture-id" || r.URL.RawQuery != confirmation {
							t.Errorf("uninstall request = %s %s", r.Method, r.URL)
						}
						if got := r.Header.Get("X-Plinth-Require-Current-Package"); got != guard {
							t.Errorf("current-package guard = %q, want %q", got, guard)
						}
					} else {
						var payload map[string]string
						if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
							t.Error(err)
						}
						if r.Method != http.MethodPost || r.URL.Path != "/api/groups/fixture-id/rules" || r.Header.Get("Content-Type") != "application/json" || payload["rule"] != "fixture.雪\"" {
							t.Errorf("grant request = %s %s body=%v", r.Method, r.URL, payload)
						}
					}
					w.WriteHeader(status)
					io.WriteString(w, "fictional response")
				})
				var err error
				wantError := status >= 300
				switch method {
				case "uninstall":
					err = client.UninstallPackage("fixture-id")
				case "uninstall-current":
					err = client.UninstallCurrentPackage("fixture-id")
					wantError = status != http.StatusNoContent
				default:
					err = client.GrantRule("fixture-id", "fixture.雪\"")
					wantError = wantError && status != 409
				}
				if (err != nil) != wantError {
					t.Fatalf("status=%d error=%v, wantError=%v", status, err, wantError)
				}
			})
		}
	}
}

func TestUninstallCurrentPackageRetriesOnlyInFlightConflict(t *testing.T) {
	type response struct {
		status int
		body   string
	}
	busy := response{http.StatusConflict, `{"error":{"code":"in-flight-operation"}}`}
	terminal := response{http.StatusConflict, `{"error":{"code":"invalid-state-transition"}}`}
	for _, tc := range []struct {
		name      string
		responses []response
		wantError string
	}{
		{"busy-then-success", []response{busy, {http.StatusNoContent, ""}}, ""},
		{"terminal-conflict", []response{terminal}, "invalid-state-transition"},
		{"busy-then-terminal", []response{busy, terminal}, "invalid-state-transition"},
		{"unstructured-conflict", []response{{http.StatusConflict, "fictional conflict"}}, "fictional conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := New("http://fixture.invalid")
			if err != nil {
				t.Fatal(err)
			}
			var bodies []*trackedBody
			client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodDelete || r.URL.RequestURI() != "/api/packages/fixture-id?confirm=current" || r.Header.Get("X-Plinth-Require-Current-Package") != "true" {
					t.Errorf("guarded retry request = %s %s (guard %q)", r.Method, r.URL, r.Header.Get("X-Plinth-Require-Current-Package"))
				}
				if len(bodies) >= len(tc.responses) {
					t.Error("unexpected extra uninstall attempt")
					return nil, errors.New("unexpected uninstall attempt")
				}
				if len(bodies) > 0 && !bodies[len(bodies)-1].closed {
					t.Error("previous response body must close before retry")
				}
				resp := tc.responses[len(bodies)]
				body := &trackedBody{Reader: strings.NewReader(resp.body)}
				bodies = append(bodies, body)
				return &http.Response{StatusCode: resp.status, Body: body}, nil
			})
			err = client.UninstallCurrentPackage("fixture-id")
			if tc.wantError == "" {
				if err != nil {
					t.Errorf("UninstallCurrentPackage() error = %v, want nil", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "status=409") || !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("UninstallCurrentPackage() error = %v, want status=409 and %q", err, tc.wantError)
			}
			if len(bodies) != len(tc.responses) {
				t.Errorf("uninstall attempts = %d, want %d", len(bodies), len(tc.responses))
			}
			for i, body := range bodies {
				if !body.closed {
					t.Errorf("response body %d was not closed", i)
				}
			}
		})
	}
}

func TestAuthenticatedWritesSendCSRFHeaders(t *testing.T) {
	archive := archiveFixture(t)
	for _, tc := range []struct {
		name           string
		request        string
		requireCurrent string
		call           func(*Client) error
	}{
		{
			name:    "install",
			request: "POST /api/packages",
			call: func(c *Client) error {
				_, err := c.InstallPackage(archive)
				return err
			},
		},
		{
			name:    "grant",
			request: "POST /api/groups/fixture-group/rules",
			call:    func(c *Client) error { return c.GrantRule("fixture-group", "fixture.rule") },
		},
		{
			name:    "uninstall",
			request: "DELETE /api/packages/fixture%2Fid%3F%23%25?confirm=true",
			call:    func(c *Client) error { return c.UninstallPackage("fixture/id?#%") },
		},
		{
			name:           "uninstall-current",
			request:        "DELETE /api/packages/fixture%2Fid%3F%23%25?confirm=current",
			requireCurrent: "true",
			call:           func(c *Client) error { return c.UninstallCurrentPackage("fixture/id?#%") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				request := r.Method + " " + r.URL.RequestURI()
				if request == "POST /api/auth/login" {
					http.SetCookie(w, &http.Cookie{Name: "plinth_session", Value: "fixture-session", Path: "/"})
					http.SetCookie(w, &http.Cookie{Name: "plinth_csrf", Value: "fixture-csrf", Path: "/api"})
					return
				}
				if request != tc.request {
					t.Errorf("request = %q, want %q", request, tc.request)
				}
				if got, want := r.Header.Get("Origin"), "http://"+r.Host; got != want {
					t.Errorf("Origin = %q, want %q", got, want)
				}
				cookie, err := r.Cookie("plinth_csrf")
				if err != nil || cookie.Value != "fixture-csrf" || r.Header.Get("X-Plinth-CSRF") != cookie.Value {
					t.Error("write must send the CSRF cookie and its matching header")
				}
				if got := r.Header.Get("X-Plinth-Require-Current-Package"); got != tc.requireCurrent {
					t.Errorf("current-package guard header = %q, want %q", got, tc.requireCurrent)
				}
				if tc.name == "install" {
					w.WriteHeader(http.StatusCreated)
					io.WriteString(w, `{"id":"fixture-id","fresh_install":true}`)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			if err := client.Login("fixture", "fictional"); err != nil {
				t.Fatal(err)
			}
			if err := tc.call(client); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAuthenticatedWriteRedirectStaysOnKernelOrigin(t *testing.T) {
	for _, sameOrigin := range []bool{true, false} {
		t.Run(fmt.Sprintf("same-origin=%t", sameOrigin), func(t *testing.T) {
			otherOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("redirect reached another origin: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusTeapot)
			}))
			defer otherOrigin.Close()
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/auth/login":
					http.SetCookie(w, &http.Cookie{Name: "plinth_session", Value: "fixture-session", Path: "/"})
					http.SetCookie(w, &http.Cookie{Name: "plinth_csrf", Value: "fixture-csrf", Path: "/"})
				case "/api/packages":
					location := "/redirected"
					if !sameOrigin {
						location = otherOrigin.URL + location
					}
					w.Header().Set("Location", location)
					w.WriteHeader(http.StatusTemporaryRedirect)
				case "/redirected":
					if r.Method != http.MethodPost || r.Header.Get("X-Plinth-CSRF") != "fixture-csrf" {
						t.Error("same-origin redirect must retain the authenticated POST")
					}
					w.WriteHeader(http.StatusCreated)
					io.WriteString(w, `{"id":"redirected-id","fresh_install":true}`)
				default:
					t.Errorf("unexpected route %s", r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			if err := client.Login("fixture", "fictional"); err != nil {
				t.Fatal(err)
			}
			result, err := client.InstallPackage(archiveFixture(t))
			if sameOrigin {
				if err != nil || result["id"] != "redirected-id" {
					t.Fatalf("same-origin install = (%#v, %v), want redirected-id", result, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "status=307") {
				t.Fatalf("cross-origin install error = %v, want HTTP 307", err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestEveryEndpointReportsRequestTransportAndStatusErrors(t *testing.T) {
	path := archiveFixture(t)
	calls := map[string]func(*Client) error{
		"login":      func(c *Client) error { return c.Login("fixture", "fictional") },
		"install":    func(c *Client) error { _, err := c.InstallPackage(path); return err },
		"uninstall":  func(c *Client) error { return c.UninstallPackage("fixture") },
		"packages":   func(c *Client) error { _, err := c.ListPackages(); return err },
		"groups":     func(c *Client) error { _, err := c.ListGroups(); return err },
		"find-group": func(c *Client) error { _, err := c.FindGroupByName("admin"); return err },
		"audit":      func(c *Client) error { _, err := c.QueryAuditCount("fixture", time.Time{}); return err },
		"grant":      func(c *Client) error { return c.GrantRule("fixture", "fixture.rule") },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			client, err := New("://invalid-base")
			if err != nil {
				t.Fatal(err)
			}
			if err := call(client); err == nil {
				t.Fatal("malformed request URL accepted")
			}
			client.Base = "http://fixture.invalid"
			sentinel := errors.New("fictional transport failure")
			client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, sentinel })
			if err := call(client); !errors.Is(err, sentinel) {
				t.Fatalf("transport error = %v, want wrapped sentinel", err)
			}
			client = newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				io.WriteString(w, "fictional denied body")
			})
			if err := call(client); err == nil || !strings.Contains(err.Error(), "status=403") || !strings.Contains(err.Error(), "fictional denied body") {
				t.Fatalf("status/body diagnostic = %v", err)
			}
		})
	}
}

func mustURL(t *testing.T, value string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

type trackedBody struct {
	io.Reader
	closed bool
}

func (body *trackedBody) Close() error { body.closed = true; return nil }

func TestEveryEndpointClosesResponseBody(t *testing.T) {
	path := archiveFixture(t)
	calls := map[string]func(*Client){
		"login":     func(c *Client) { _ = c.Login("fixture", "fictional") },
		"install":   func(c *Client) { _, _ = c.InstallPackage(path) },
		"uninstall": func(c *Client) { _ = c.UninstallPackage("fixture") },
		"packages":  func(c *Client) { _, _ = c.ListPackages() },
		"groups":    func(c *Client) { _, _ = c.ListGroups() },
		"audit":     func(c *Client) { _, _ = c.QueryAuditCount("fixture", time.Time{}) },
		"grant":     func(c *Client) { _ = c.GrantRule("fixture", "fixture.rule") },
	}
	for name, call := range calls {
		for _, status := range []int{200, 403, 409} {
			t.Run(fmt.Sprintf("%s/%d", name, status), func(t *testing.T) {
				client, err := New("http://fixture.invalid")
				if err != nil {
					t.Fatal(err)
				}
				body := &trackedBody{Reader: strings.NewReader(`{"items":[],"groups":[],"total":3,"id":"fixture-id"}`)}
				client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: status, Header: http.Header{"Set-Cookie": {"plinth_session=fictional; Path=/"}}, Body: body}, nil
				})
				call(client)
				if !body.closed {
					t.Fatal("response body was not closed before returning")
				}
			})
		}
	}
}

func TestDefaultClientBoundsRequestLifetime(t *testing.T) {
	client, err := New("http://fixture.invalid")
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		deadline, ok := request.Context().Deadline()
		if !ok {
			t.Error("default client sent an unbounded request")
		} else if remaining := time.Until(deadline); remaining <= 0 || remaining > time.Minute {
			t.Errorf("default request has unreasonable remaining deadline %s", remaining)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"items":[]}`))}, nil
	})
	if _, err := client.ListPackages(); err != nil {
		t.Fatal(err)
	}
}
