// Package pihole is a small client for the Pi-hole v6 REST API.
package pihole

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Client talks to a single Pi-hole instance. It is safe for concurrent use.
type Client struct {
	baseURL  string
	password string
	http     *http.Client
	// longHTTP is used for slow endpoints such as a gravity rebuild.
	longHTTP *http.Client

	// Timings for WaitReady; fields so tests can shorten them.
	restartSettle time.Duration
	readyTimeout  time.Duration
	readyPoll     time.Duration

	mu  sync.Mutex
	sid string
}

// Options configures a Client.
type Options struct {
	InsecureSkipVerify bool
	Timeout            time.Duration
}

// New creates a client for the Pi-hole at baseURL (e.g. "http://192.168.1.2").
// A trailing "/admin" or "/api" on the URL is tolerated.
func New(baseURL, password string, opts Options) *Client {
	u := strings.TrimRight(baseURL, "/")
	u = strings.TrimSuffix(u, "/admin")
	u = strings.TrimSuffix(u, "/api")

	if opts.Timeout == 0 {
		opts.Timeout = 60 * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if opts.InsecureSkipVerify {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // opt-in for self-signed Pi-hole certs
	}
	return &Client{
		baseURL:  u,
		password: password,
		http:     &http.Client{Transport: tr, Timeout: opts.Timeout},
		longHTTP: &http.Client{Transport: tr, Timeout: 15 * time.Minute},

		restartSettle: 3 * time.Second,
		readyTimeout:  2 * time.Minute,
		readyPoll:     2 * time.Second,
	}
}

// BaseURL returns the normalised base URL of the instance.
func (c *Client) BaseURL() string { return c.baseURL }

// APIError is returned when the Pi-hole answers with a non-2xx status.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("pihole API returned %d: %s", e.Status, strings.TrimSpace(e.Body))
	if e.Status == http.StatusForbidden && (strings.Contains(e.Body, "read-only") || strings.Contains(e.Body, "Unable to export")) {
		msg += " (an app password can only do this when webserver.api.app_sudo is true on this Pi-hole; " +
			"enable it or use the web password)"
	}
	return msg
}

// Login authenticates and stores a session ID. It is called automatically
// on first use and whenever the session expires.
func (c *Client) Login(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loginLocked(ctx)
}

func (c *Client) loginLocked(ctx context.Context) error {
	body, _ := json.Marshal(map[string]string{"password": c.password})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/auth", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("login to %s: %w", c.baseURL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("login to %s: %w", c.baseURL, &APIError{Status: resp.StatusCode, Body: string(raw)})
	}
	var out struct {
		Session struct {
			Valid   bool    `json:"valid"`
			SID     *string `json:"sid"`
			Message string  `json:"message"`
		} `json:"session"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("login to %s: decode response: %w", c.baseURL, err)
	}
	if !out.Session.Valid {
		return fmt.Errorf("login to %s: session not valid (%s)", c.baseURL, out.Session.Message)
	}
	c.sid = ""
	if out.Session.SID != nil {
		c.sid = *out.Session.SID // nil when the Pi-hole has no password set
	}
	return nil
}

// Logout ends the session so it does not occupy one of the Pi-hole's
// limited API session slots.
func (c *Client) Logout(ctx context.Context) error {
	c.mu.Lock()
	sid := c.sid
	c.sid = ""
	c.mu.Unlock()
	if sid == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.baseURL+"/api/auth", nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-FTL-SID", sid)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

type requestFactory func() (*http.Request, error)

// do sends a request, logging in first if needed and retrying once on 401.
func (c *Client) do(ctx context.Context, hc *http.Client, build requestFactory) ([]byte, http.Header, error) {
	for attempt := 0; attempt < 2; attempt++ {
		c.mu.Lock()
		if c.sid == "" && attempt == 0 {
			if err := c.loginLocked(ctx); err != nil {
				c.mu.Unlock()
				return nil, nil, err
			}
		}
		sid := c.sid
		c.mu.Unlock()

		req, err := build()
		if err != nil {
			return nil, nil, err
		}
		req = req.WithContext(ctx)
		if sid != "" {
			req.Header.Set("X-FTL-SID", sid)
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, nil, err
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.mu.Lock()
			err := c.loginLocked(ctx)
			c.mu.Unlock()
			if err != nil {
				return nil, nil, err
			}
			continue
		}
		if resp.StatusCode/100 != 2 {
			return nil, nil, &APIError{Status: resp.StatusCode, Body: string(raw)}
		}
		return raw, resp.Header, nil
	}
	return nil, nil, errors.New("unreachable")
}

func (c *Client) jsonRequest(ctx context.Context, method, path string, in any, out any) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}
	raw, _, err := c.do(ctx, c.http, func() (*http.Request, error) {
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(payload)
		}
		req, err := http.NewRequest(method, c.baseURL+path, body)
		if err != nil {
			return nil, err
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, nil
	})
	if err != nil {
		return fmt.Errorf("%s %s%s: %w", method, c.baseURL, path, err)
	}
	if out != nil {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber() // keep numbers exactly as the Pi-hole sent them
		if err := dec.Decode(out); err != nil {
			return fmt.Errorf("%s %s%s: decode response: %w", method, c.baseURL, path, err)
		}
	}
	return nil
}

// GetJSON fetches an API path (e.g. "/api/groups") as a generic JSON object.
func (c *Client) GetJSON(ctx context.Context, path string) (map[string]any, error) {
	var out map[string]any
	if err := c.jsonRequest(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetConfig returns the "config" object from GET /api/config.
func (c *Client) GetConfig(ctx context.Context) (map[string]any, error) {
	var out struct {
		Config map[string]any `json:"config"`
	}
	if err := c.jsonRequest(ctx, http.MethodGet, "/api/config", nil, &out); err != nil {
		return nil, err
	}
	if out.Config == nil {
		return nil, fmt.Errorf("GET %s/api/config: response has no config object", c.baseURL)
	}
	return out.Config, nil
}

// PatchConfig applies a partial config via PATCH /api/config.
func (c *Client) PatchConfig(ctx context.Context, patch map[string]any) error {
	return c.jsonRequest(ctx, http.MethodPatch, "/api/config", map[string]any{"config": patch}, nil)
}

// ExportTeleporter downloads a Teleporter backup archive (zip).
func (c *Client) ExportTeleporter(ctx context.Context) ([]byte, error) {
	raw, hdr, err := c.do(ctx, c.http, func() (*http.Request, error) {
		return http.NewRequest(http.MethodGet, c.baseURL+"/api/teleporter", nil)
	})
	if err != nil {
		return nil, fmt.Errorf("GET %s/api/teleporter: %w", c.baseURL, err)
	}
	if ct := hdr.Get("Content-Type"); ct != "" && !strings.Contains(ct, "zip") && !strings.Contains(ct, "octet-stream") {
		return nil, fmt.Errorf("GET %s/api/teleporter: unexpected content type %q", c.baseURL, ct)
	}
	return raw, nil
}

// GravityImport selects which gravity database tables a Teleporter import restores.
type GravityImport struct {
	Group             bool `json:"group"`
	Adlist            bool `json:"adlist"`
	AdlistByGroup     bool `json:"adlist_by_group"`
	Domainlist        bool `json:"domainlist"`
	DomainlistByGroup bool `json:"domainlist_by_group"`
	Client            bool `json:"client"`
	ClientByGroup     bool `json:"client_by_group"`
}

// ImportOptions selects what a Teleporter import restores.
type ImportOptions struct {
	Config     bool          `json:"config"`
	DHCPLeases bool          `json:"dhcp_leases"`
	Gravity    GravityImport `json:"gravity"`
}

// ImportTeleporter uploads a Teleporter archive, restoring only what opts selects.
func (c *Client) ImportTeleporter(ctx context.Context, archive []byte, opts ImportOptions) error {
	importJSON, err := json.Marshal(opts)
	if err != nil {
		return err
	}
	_, _, err = c.do(ctx, c.http, func() (*http.Request, error) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("file", "piholesync-teleporter.zip")
		if err != nil {
			return nil, err
		}
		if _, err := fw.Write(archive); err != nil {
			return nil, err
		}
		if err := mw.WriteField("import", string(importJSON)); err != nil {
			return nil, err
		}
		if err := mw.Close(); err != nil {
			return nil, err
		}
		req, err := http.NewRequest(http.MethodPost, c.baseURL+"/api/teleporter", &buf)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		return req, nil
	})
	if err != nil {
		return fmt.Errorf("POST %s/api/teleporter: %w", c.baseURL, err)
	}
	return nil
}

// WaitReady waits for the Pi-hole's API to answer again after an action that
// restarts FTL (a Teleporter import, or a settings change that needs one).
// FTL restarts only after it has sent its response, so it first waits a short
// settle time for the restart to begin, then polls until an authenticated
// request succeeds.
func (c *Client) WaitReady(ctx context.Context) error {
	if err := sleep(ctx, c.restartSettle); err != nil {
		return err
	}
	deadline := time.Now().Add(c.readyTimeout)
	for {
		// GET /api/auth is cheap and checks the session; do() logs in again
		// if the session did not survive the restart.
		_, err := c.GetJSON(ctx, "/api/auth")
		if err == nil {
			return nil
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status/100 == 4 {
			return err // FTL is up and refused us; waiting will not help
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not come back within %s after restart: %w", c.baseURL, c.readyTimeout, err)
		}
		if err := sleep(ctx, c.readyPoll); err != nil {
			return err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// UpdateGravity rebuilds the gravity database (downloads adlists). This can
// take several minutes.
func (c *Client) UpdateGravity(ctx context.Context) error {
	_, _, err := c.do(ctx, c.longHTTP, func() (*http.Request, error) {
		return http.NewRequest(http.MethodPost, c.baseURL+"/api/action/gravity", nil)
	})
	if err != nil {
		return fmt.Errorf("POST %s/api/action/gravity: %w", c.baseURL, err)
	}
	return nil
}
