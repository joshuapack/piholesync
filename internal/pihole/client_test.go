package pihole

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fakePihole(t *testing.T) (*httptest.Server, *atomic.Int32, *ImportOptions, *[]byte) {
	t.Helper()
	var logins atomic.Int32
	var gotOpts ImportOptions
	var gotFile []byte
	sid := "sid-1"
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Password string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Password != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		n := logins.Add(1)
		sid = "sid-" + string(rune('0'+n))
		_ = json.NewEncoder(w).Encode(map[string]any{"session": map[string]any{"valid": true, "sid": sid}})
	})
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-FTL-SID") != sid {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /api/config", auth(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"config":{"dns":{"upstreams":["1.1.1.1"],"port":53}},"took":0.1}`)
	}))
	mux.HandleFunc("POST /api/teleporter", auth(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		_ = json.Unmarshal([]byte(r.FormValue("import")), &gotOpts)
		f, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		gotFile, _ = io.ReadAll(f)
		_, _ = io.WriteString(w, `{"processed":[]}`)
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	// Expire the session after first login to exercise re-auth.
	return srv, &logins, &gotOpts, &gotFile
}

func TestClientLoginAndReauth(t *testing.T) {
	srv, logins, _, _ := fakePihole(t)
	c := New(srv.URL+"/admin/", "secret", Options{})
	ctx := context.Background()

	cfg, err := c.GetConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dns := cfg["dns"].(map[string]any)
	if dns["port"] != json.Number("53") {
		t.Fatalf("port = %#v, want json.Number 53", dns["port"])
	}
	// Invalidate our session; the client should log in again transparently.
	c.mu.Lock()
	c.sid = "stale"
	c.mu.Unlock()
	if _, err := c.GetConfig(ctx); err != nil {
		t.Fatal(err)
	}
	if got := logins.Load(); got != 2 {
		t.Fatalf("logins = %d, want 2", got)
	}
}

func TestClientBadPassword(t *testing.T) {
	srv, _, _, _ := fakePihole(t)
	c := New(srv.URL, "wrong", Options{})
	if _, err := c.GetConfig(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestImportTeleporter(t *testing.T) {
	srv, _, gotOpts, gotFile := fakePihole(t)
	c := New(srv.URL, "secret", Options{})
	opts := ImportOptions{Gravity: GravityImport{Group: true, Adlist: true}}
	if err := c.ImportTeleporter(context.Background(), []byte("zipdata"), opts); err != nil {
		t.Fatal(err)
	}
	if string(*gotFile) != "zipdata" {
		t.Fatalf("file = %q", *gotFile)
	}
	if *gotOpts != opts {
		t.Fatalf("opts = %+v, want %+v", *gotOpts, opts)
	}
}

func TestWaitReadyAfterRestart(t *testing.T) {
	var down atomic.Int32
	down.Store(3) // the first three requests fail as if FTL were restarting
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		if down.Add(-1) >= 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/api/auth" && r.Method == http.MethodPost {
			_, _ = io.WriteString(w, `{"session":{"valid":true,"sid":"s"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"session":{"valid":true}}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New(srv.URL, "pw", Options{})
	c.restartSettle, c.readyPoll, c.readyTimeout = time.Millisecond, time.Millisecond, time.Second
	if err := c.WaitReady(context.Background()); err != nil {
		t.Fatal(err)
	}
	if down.Load() >= 0 {
		t.Fatal("WaitReady returned before the server came back")
	}
}

func TestWaitReadyTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c := New(srv.URL, "pw", Options{})
	c.restartSettle, c.readyPoll, c.readyTimeout = time.Millisecond, time.Millisecond, 20*time.Millisecond
	if err := c.WaitReady(context.Background()); err == nil {
		t.Fatal("expected timeout error")
	}
}

func TestAppSudoHint(t *testing.T) {
	err := &APIError{Status: 403, Body: `{"error":{"key":"forbidden","message":"Unable to change configuration (read-only)"}}`}
	if !strings.Contains(err.Error(), "app_sudo") {
		t.Fatalf("missing app_sudo hint: %s", err)
	}
	other := &APIError{Status: 403, Body: "nope"}
	if strings.Contains(other.Error(), "app_sudo") {
		t.Fatalf("unexpected hint: %s", other)
	}
}
