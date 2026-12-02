package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/joshuapack/piholesync/internal/config"
	"github.com/joshuapack/piholesync/internal/pihole"
)

type fakeAPI struct {
	url      string
	gravity  map[string]map[string]any
	cfg      map[string]any
	imports  int
	gravRuns int
	patches  []map[string]any
	exports  int
	calls    []string // order of write/wait calls
	// gravityFails makes the next N UpdateGravity calls fail.
	gravityFails int
}

func (f *fakeAPI) BaseURL() string { return f.url }
func (f *fakeAPI) GetJSON(_ context.Context, path string) (map[string]any, error) {
	return clone(f.gravity[path]), nil
}
func (f *fakeAPI) GetConfig(context.Context) (map[string]any, error) { return clone(f.cfg), nil }
func (f *fakeAPI) PatchConfig(_ context.Context, p map[string]any) error {
	f.patches = append(f.patches, p)
	f.calls = append(f.calls, "patch")
	return nil
}
func (f *fakeAPI) ExportTeleporter(context.Context) ([]byte, error) {
	f.exports++
	return []byte("zip"), nil
}
func (f *fakeAPI) ImportTeleporter(context.Context, []byte, pihole.ImportOptions) error {
	f.imports++
	f.calls = append(f.calls, "import")
	return nil
}
func (f *fakeAPI) UpdateGravity(context.Context) error {
	f.gravRuns++
	f.calls = append(f.calls, "gravity")
	if f.gravityFails > 0 {
		f.gravityFails--
		return errors.New("connection refused")
	}
	return nil
}
func (f *fakeAPI) WaitReady(context.Context) error {
	f.calls = append(f.calls, "wait")
	return nil
}

func clone(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func newPrimary() *fakeAPI {
	return &fakeAPI{
		url: "primary",
		gravity: map[string]map[string]any{
			"/api/groups":  {"groups": []any{map[string]any{"name": "Default"}}, "took": 0.1},
			"/api/lists":   {"lists": []any{map[string]any{"address": "https://a", "number": 10}}},
			"/api/domains": {"domains": []any{}},
			"/api/clients": {"clients": []any{}},
		},
		cfg: map[string]any{"dns": map[string]any{
			"upstreams": []any{"1.1.1.1"},
			"hosts":     []any{"192.168.1.10 nas.lan"},
			"interface": "eth0",
		}},
	}
}

func TestSyncDetectsChanges(t *testing.T) {
	cfg := config.Default()
	primary := newPrimary()
	sec := &fakeAPI{url: "sec", cfg: map[string]any{"dns": map[string]any{
		"upstreams": []any{"1.1.1.1"},
		"hosts":     []any{},
		"interface": "eth1",
	}}}
	s := New(cfg, primary, []API{sec}, slog.New(slog.NewTextHandler(io.Discard, nil)), false)
	ctx := context.Background()

	// First run: everything is new.
	if err := s.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if sec.imports != 1 || sec.gravRuns != 1 {
		t.Fatalf("first run: imports=%d gravRuns=%d, want 1/1", sec.imports, sec.gravRuns)
	}
	wantPatch := map[string]any{"dns": map[string]any{"hosts": []any{"192.168.1.10 nas.lan"}}}
	if len(sec.patches) != 1 || !reflect.DeepEqual(sec.patches[0], wantPatch) {
		t.Fatalf("patches = %#v, want %#v (dns.interface must be excluded)", sec.patches, wantPatch)
	}

	// Second run, nothing changed (adlist count changes don't count).
	primary.gravity["/api/lists"]["lists"].([]any)[0].(map[string]any)["number"] = 99
	primary.gravity["/api/groups"]["took"] = 0.5
	if err := s.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if sec.imports != 1 || len(sec.patches) != 1 || primary.exports != 1 {
		t.Fatalf("no-op run changed things: imports=%d patches=%d exports=%d", sec.imports, len(sec.patches), primary.exports)
	}

	// A domain added on the primary: import again but no gravity rebuild.
	primary.gravity["/api/domains"]["domains"] = []any{map[string]any{"domain": "ads.example"}}
	if err := s.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if sec.imports != 2 || sec.gravRuns != 1 {
		t.Fatalf("domain change: imports=%d gravRuns=%d, want 2/1", sec.imports, sec.gravRuns)
	}
}

func TestFullSyncInterval(t *testing.T) {
	cfg := config.Default()
	cfg.Settings.Enabled = false
	primary := newPrimary()
	sec := &fakeAPI{url: "sec"}
	s := New(cfg, primary, []API{sec}, slog.New(slog.NewTextHandler(io.Discard, nil)), false)
	now := time.Unix(0, 0)
	s.now = func() time.Time { return now }
	ctx := context.Background()

	_ = s.RunOnce(ctx)
	now = now.Add(time.Hour)
	_ = s.RunOnce(ctx)
	if sec.imports != 1 {
		t.Fatalf("imports = %d, want 1", sec.imports)
	}
	now = now.Add(cfg.FullSyncInterval)
	_ = s.RunOnce(ctx)
	if sec.imports != 2 {
		t.Fatalf("imports after full-sync interval = %d, want 2", sec.imports)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	primary := newPrimary()
	sec := &fakeAPI{url: "sec", cfg: map[string]any{"dns": map[string]any{}}}
	s := New(config.Default(), primary, []API{sec}, slog.New(slog.NewTextHandler(io.Discard, nil)), true)
	if err := s.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sec.imports != 0 || len(sec.patches) != 0 || sec.gravRuns != 0 {
		t.Fatalf("dry run wrote: %+v", sec)
	}
}

func TestMissingIncludePath(t *testing.T) {
	cfg := config.Default()
	cfg.Settings.Include = []string{"nope"}
	s := New(cfg, newPrimary(), []API{&fakeAPI{url: "sec"}}, slog.New(slog.NewTextHandler(io.Discard, nil)), false)
	if err := s.RunOnce(context.Background()); err == nil {
		t.Fatal("expected error for unknown include path")
	}
}

func TestImportWaitsForRestart(t *testing.T) {
	primary := newPrimary()
	sec := &fakeAPI{url: "sec", cfg: map[string]any{"dns": map[string]any{}}}
	s := New(config.Default(), primary, []API{sec}, slog.New(slog.NewTextHandler(io.Discard, nil)), false)
	if err := s.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Import restarts FTL, so wait before rebuilding gravity; a settings
	// patch can restart it too, so wait after that as well.
	want := []string{"import", "wait", "gravity", "patch", "wait"}
	if !reflect.DeepEqual(sec.calls, want) {
		t.Fatalf("calls = %v, want %v", sec.calls, want)
	}
}

func TestFailedRebuildDoesNotReimport(t *testing.T) {
	cfg := config.Default()
	cfg.Settings.Enabled = false
	primary := newPrimary()
	sec := &fakeAPI{url: "sec", gravityFails: 1}
	s := New(cfg, primary, []API{sec}, slog.New(slog.NewTextHandler(io.Discard, nil)), false)
	ctx := context.Background()

	if err := s.RunOnce(ctx); err == nil {
		t.Fatal("first run: expected the gravity rebuild error")
	}
	if sec.imports != 1 || sec.gravRuns != 1 {
		t.Fatalf("first run: imports=%d gravRuns=%d, want 1/1", sec.imports, sec.gravRuns)
	}
	// Second run retries only the rebuild; importing again would restart FTL again.
	if err := s.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if sec.imports != 1 || sec.gravRuns != 2 {
		t.Fatalf("second run: imports=%d gravRuns=%d, want 1/2", sec.imports, sec.gravRuns)
	}
	// Third run: nothing left to do.
	if err := s.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if sec.imports != 1 || sec.gravRuns != 2 {
		t.Fatalf("third run: imports=%d gravRuns=%d, want 1/2", sec.imports, sec.gravRuns)
	}
}

func TestNoRebuildWhenOnlyDomainsChange(t *testing.T) {
	cfg := config.Default()
	cfg.Settings.Enabled = false
	primary := newPrimary()
	sec := &fakeAPI{url: "sec"}
	s := New(cfg, primary, []API{sec}, slog.New(slog.NewTextHandler(io.Discard, nil)), false)
	ctx := context.Background()
	_ = s.RunOnce(ctx)
	sec.calls = nil
	primary.gravity["/api/domains"]["domains"] = []any{map[string]any{"domain": "x.example"}}
	if err := s.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []string{"import", "wait"}; !reflect.DeepEqual(sec.calls, want) {
		t.Fatalf("calls = %v, want %v", sec.calls, want)
	}
}
