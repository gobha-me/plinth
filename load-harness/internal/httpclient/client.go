// Package httpclient wraps /api/auth/login, /api/packages install/uninstall,
// and package-list lookups. All calls are session-cookie-based; a dedicated
// cookie jar is built per Client so concurrent Clients do not share auth.
package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const requestTimeout = 30 * time.Second

// Client targets a single plinth kernel base URL (e.g. http://localhost:8080).
type Client struct {
	Base       string
	http       *http.Client
	ctx        context.Context
	SessionTok string // raw session token (plaintext); set after Login.
}

// New returns a fresh Client with its own cookie jar.
func New(base string) (*Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	return &Client{
		Base: base,
		http: &http.Client{
			Jar:     jar,
			Timeout: requestTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				// A redirect can change DELETE to GET or target a different ID.
				if via[0].Method == http.MethodDelete {
					return http.ErrUseLastResponse
				}
				// Keep headers from authenticated writes on the kernel origin.
				if origin := via[0].Header.Get("Origin"); origin != "" && origin != requestOrigin(req.URL) {
					return http.ErrUseLastResponse
				}
				if len(via) >= 10 {
					return fmt.Errorf("stopped after 10 redirects")
				}
				return nil
			},
		},
	}, nil
}

// WithContext returns a client view with the same HTTP transport and cookie jar.
func (c *Client) WithContext(ctx context.Context) *Client {
	bound := *c
	bound.ctx = ctx
	return &bound
}

func (c *Client) requestContext() context.Context {
	if c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

func requestOrigin(u *url.URL) string {
	return u.Scheme + "://" + u.Host
}

func (c *Client) setCSRFHeaders(req *http.Request) {
	req.Header.Set("Origin", requestOrigin(req.URL))
	for _, cookie := range c.http.Jar.Cookies(req.URL) {
		if cookie.Name == "plinth_csrf" {
			req.Header.Set("X-Plinth-CSRF", cookie.Value)
			return
		}
	}
}

// Login POSTs /api/auth/login and captures the session cookie. The raw
// session token is extracted from the `plinth_session` Set-Cookie value
// so WS auth can reuse it.
func (c *Client) Login(username, password string) error {
	body, _ := json.Marshal(map[string]string{
		"username": username,
		"password": password,
	})
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodPost, c.Base+"/api/auth/login",
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("login: status=%d body=%s", resp.StatusCode,
			string(bodyBytes))
	}
	u, _ := url.Parse(c.Base)
	for _, ck := range c.http.Jar.Cookies(u) {
		if ck.Name == "plinth_session" {
			c.SessionTok = ck.Value
			return nil
		}
	}
	return fmt.Errorf("login: no plinth_session cookie in response")
}

// RequireGuardedPackageCleanup checks that the kernel reports install ownership
// and supports a conditional DELETE before the harness uploads any package.
func (c *Client) RequireGuardedPackageCleanup() error {
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodGet,
		c.Base+"/api/packages?limit=1", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Origin", requestOrigin(req.URL))
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("package cleanup compatibility check: status=%d", resp.StatusCode)
	}
	if resp.Header.Get("X-Plinth-Guarded-Package-Cleanup") != "true" {
		return fmt.Errorf("kernel lacks guarded package cleanup support; use a compatible kernel or pass --keep-driver")
	}
	return nil
}

// InstallResponseReadError carries the ID and install outcome when an HTTP
// 201 response ended early after sending a complete JSON record.
type InstallResponseReadError struct {
	PackageID    string
	FreshInstall bool
	err          error
}

func (e *InstallResponseReadError) Error() string { return e.err.Error() }

func (e *InstallResponseReadError) Unwrap() error { return e.err }

// InstallPackage POSTs a .zip as multipart/form-data field `package` and
// returns the parsed JSON response. HTTP 201 requires a package ID.
// An InstallResponseReadError exposes the ID for cleanup when available.
func (c *Client) InstallPackage(zipPath string) (map[string]any, error) {
	if err := c.requestContext().Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(zipPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("package", filepath.Base(zipPath))
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(part, f); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}

	req, err := http.NewRequest(http.MethodPost, c.Base+"/api/packages",
		&buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	c.setCSRFHeaders(req)
	// Once the upload starts, wait for the bounded HTTP response so a
	// committed install can still report the package ID for cleanup.
	if err := c.requestContext().Err(); err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	bodyBytes, readErr := io.ReadAll(resp.Body)
	var parsed map[string]any
	decodeErr := json.Unmarshal(bodyBytes, &parsed)
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		if decodeErr != nil {
			parsed = nil
		}
		return parsed, fmt.Errorf("install: status=%d body=%s",
			resp.StatusCode, string(bodyBytes))
	}
	id, _ := parsed["id"].(string)
	hasID := strings.TrimSpace(id) != ""
	if readErr != nil {
		err := fmt.Errorf("install: read response body: %w", readErr)
		if resp.StatusCode == http.StatusCreated && decodeErr == nil && hasID {
			freshInstall, _ := parsed["fresh_install"].(bool)
			return nil, &InstallResponseReadError{
				PackageID:    id,
				FreshInstall: freshInstall,
				err:          err,
			}
		}
		return nil, err
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("install: decode response body: %w", decodeErr)
	}
	if parsed == nil {
		return nil, fmt.Errorf("install: expected a JSON object in response body")
	}
	if resp.StatusCode == http.StatusCreated && !hasID {
		return nil, fmt.Errorf("install: HTTP 201 response has no package ID")
	}
	return parsed, nil
}

// UninstallPackage sends DELETE /api/packages/{id}?confirm=true. Non-2xx
// returns an error with the response body included.
func (c *Client) UninstallPackage(id string) error {
	_, err := c.uninstallPackage(context.Background(), id, false)
	return err
}

// UninstallCurrentPackage uninstalls a package only if its ID still refers
// to the current version. It retries while the kernel reports the package
// is locked by another operation, up to the normal request timeout in total.
func (c *Client) UninstallCurrentPackage(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()

	// Fresh installs can schedule an RBAC probe that briefly holds the
	// package-name lock needed by DELETE.
	delay := 100 * time.Millisecond
	for {
		busy, err := c.uninstallPackage(ctx, id, true)
		if !busy {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%v: %w", err, ctx.Err())
		}
		delay = min(2*delay, time.Second)
	}
}

func (c *Client) uninstallPackage(ctx context.Context, id string, requireCurrent bool) (busy bool, err error) {
	confirmation := "true"
	if requireCurrent {
		// Older kernels reject this value instead of ignoring the guard.
		confirmation = "current"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		c.Base+"/api/packages/"+url.PathEscape(id)+"?confirm="+confirmation, nil)
	if err != nil {
		return false, err
	}
	if requireCurrent {
		req.Header.Set("X-Plinth-Require-Current-Package", "true")
	}
	c.setCSRFHeaders(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent ||
		(!requireCurrent && resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return false, nil
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	if requireCurrent && resp.StatusCode == http.StatusConflict {
		var failure struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		busy = json.Unmarshal(bodyBytes, &failure) == nil && failure.Error.Code == "in-flight-operation"
	}
	return busy, fmt.Errorf("uninstall: status=%d body=%s", resp.StatusCode, bodyBytes)
}

// ListPackages returns every package state, including failed installs.
func (c *Client) ListPackages() ([]map[string]any, error) {
	packages := make([]map[string]any, 0)
	for {
		page, more, err := c.listPackagesPage(len(packages))
		if err != nil {
			return nil, err
		}
		packages = append(packages, page...)
		if !more {
			return packages, nil
		}
	}
}

func (c *Client) listPackagesPage(offset int) ([]map[string]any, bool, error) {
	const maxPageSize = 200 // Limit enforced by the kernel.
	endpoint := fmt.Sprintf("%s/api/packages?include_failed=1&limit=%d&offset=%d",
		c.Base, maxPageSize, offset)
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, false, fmt.Errorf("list: offset=%d status=%d body=%s",
			offset, resp.StatusCode, string(bodyBytes))
	}
	var out struct {
		Items  []map[string]any `json:"items"`
		Limit  *int             `json:"limit"`
		Offset int              `json:"offset"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, false, err
	}
	limit := maxPageSize
	if out.Limit != nil {
		limit = *out.Limit
	}
	if out.Items == nil || limit < 1 || limit > maxPageSize || len(out.Items) > limit {
		return nil, false, fmt.Errorf("list: invalid page at offset %d", offset)
	}
	if out.Offset != offset {
		return nil, false, fmt.Errorf("list: response did not confirm offset %d", offset)
	}
	return out.Items, len(out.Items) == limit, nil
}

// ListGroups fetches /api/groups and returns the parsed body. Response
// shape is {"groups":[...]} per kernel/groups/handlers.cpp; each entry
// carries at least `id` and `name`.
func (c *Client) ListGroups() ([]map[string]any, error) {
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodGet, c.Base+"/api/groups", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("groups list: status=%d body=%s",
			resp.StatusCode, string(bodyBytes))
	}
	var out struct {
		Groups []map[string]any `json:"groups"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Groups, nil
}

// FindGroupByName returns the UUID of the group with the given name,
// or an error if no such group exists. The built-in admin group is
// seeded with name "admin".
func (c *Client) FindGroupByName(name string) (string, error) {
	groups, err := c.ListGroups()
	if err != nil {
		return "", err
	}
	for _, g := range groups {
		if n, _ := g["name"].(string); n == name {
			if id, _ := g["id"].(string); id != "" {
				return id, nil
			}
			return "", fmt.Errorf("group %q has no id field", name)
		}
	}
	return "", fmt.Errorf("group %q not found", name)
}

// QueryAuditCount returns the count of audit_log rows matching
// `action` (exact match). The caller is responsible for ensuring
// the DB baseline is zero for the action of interest before the run
// starts (LH-2 relies on schema reset via `--dev`). `sinceTs` is
// ignored today because the endpoint's `start=<iso8601>` parameter
// trips a PG protocol error under drogon's async binder — see
// kernel/audit/handlers.cpp SELECT_SQL + CHANGELOG LH-2 entry for
// the deviation. Safe to pass the zero value.
//
// Requires the caller to hold `kernel.admin` (the endpoint's
// registered rbac rule per kernel/audit/handlers.cpp:291). Intended
// for LH-2 teardown sampling of realtime.broker.* audit counts.
func (c *Client) QueryAuditCount(action string, _ time.Time) (int, error) {
	q := url.Values{}
	q.Set("action", action)
	q.Set("limit", "1")
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodGet,
		c.Base+"/api/audit?"+q.Encode(), nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("audit query: status=%d body=%s",
			resp.StatusCode, string(bodyBytes))
	}
	var out struct {
		Total *int `json:"total"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	if out.Total == nil || *out.Total < 0 {
		return 0, fmt.Errorf("audit query: missing or invalid total")
	}
	return *out.Total, nil
}

// GrantRule POSTs /api/groups/{groupID}/rules with {"rule": rule}.
// Treats 409 (rule already granted) as success for idempotency under
// repeated harness setups; any other non-2xx status returns an error
// with the body attached.
func (c *Client) GrantRule(groupID, rule string) error {
	body, _ := json.Marshal(map[string]string{"rule": rule})
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodPost,
		c.Base+"/api/groups/"+groupID+"/rules",
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.setCSRFHeaders(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusConflict {
		return nil // already granted — idempotent
	}
	return fmt.Errorf("grant rule %q to group %s: status=%d body=%s",
		rule, groupID, resp.StatusCode, string(bodyBytes))
}
