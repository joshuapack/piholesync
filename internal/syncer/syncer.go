// Package syncer copies Pi-hole state from a primary to its secondaries.
package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/joshuapack/piholesync/internal/config"
	"github.com/joshuapack/piholesync/internal/pihole"
)

// Component names used for change detection.
const (
	compGroups   = "groups"
	compAdlists  = "adlists"
	compDomains  = "domains"
	compClients  = "clients"
	compSettings = "settings"
)

// gravityEndpoints maps each gravity component to the API path read for
// change detection and the per-item fields ignored because they change
// without the user editing anything (gravity runs, hostname lookups).
var gravityEndpoints = map[string]struct {
	path   string
	ignore []string
}{
	compGroups:  {"/api/groups", nil},
	compAdlists: {"/api/lists", []string{"number", "invalid_domains", "abp_entries", "status", "date_updated"}},
	compDomains: {"/api/domains", nil},
	compClients: {"/api/clients", []string{"name"}},
}

// API is the subset of the Pi-hole client the syncer needs.
type API interface {
	BaseURL() string
	GetJSON(ctx context.Context, path string) (map[string]any, error)
	GetConfig(ctx context.Context) (map[string]any, error)
	PatchConfig(ctx context.Context, patch map[string]any) error
	ExportTeleporter(ctx context.Context) ([]byte, error)
	ImportTeleporter(ctx context.Context, archive []byte, opts pihole.ImportOptions) error
	UpdateGravity(ctx context.Context) error
	// WaitReady blocks until the instance answers again after an FTL restart.
	WaitReady(ctx context.Context) error
}

type target struct {
	api      API
	synced   map[string]string // component -> primary hash last applied
	lastFull time.Time
	// gravityPending is set when adlists were imported but the gravity
	// rebuild has not succeeded yet. It is retried on its own, without
	// importing again, because every import restarts FTL.
	gravityPending bool
}

// Syncer holds the sync state between runs.
type Syncer struct {
	cfg     config.Config
	primary API
	targets []*target
	log     *slog.Logger
	dryRun  bool
	now     func() time.Time
}

// New builds a Syncer.
func New(cfg config.Config, primary API, secondaries []API, log *slog.Logger, dryRun bool) *Syncer {
	s := &Syncer{cfg: cfg, primary: primary, log: log, dryRun: dryRun, now: time.Now}
	for _, api := range secondaries {
		s.targets = append(s.targets, &target{api: api, synced: map[string]string{}})
	}
	return s
}

// snapshot is the primary's state for one run.
type snapshot struct {
	hashes   map[string]string
	settings map[string]any // flattened settings leaves
	archive  []byte         // teleporter export, fetched lazily
}

// RunOnce checks the primary for changes and pushes them to every secondary.
// A failing secondary does not stop the others; their errors are joined.
func (s *Syncer) RunOnce(ctx context.Context) error {
	snap, err := s.takeSnapshot(ctx)
	if err != nil {
		return fmt.Errorf("read primary %s: %w", s.primary.BaseURL(), err)
	}
	var errs []error
	for _, t := range s.targets {
		if err := s.syncTarget(ctx, t, snap); err != nil {
			s.log.Error("sync failed", "secondary", t.api.BaseURL(), "err", err)
			errs = append(errs, fmt.Errorf("%s: %w", t.api.BaseURL(), err))
		}
	}
	return errors.Join(errs...)
}

func (s *Syncer) takeSnapshot(ctx context.Context) (*snapshot, error) {
	snap := &snapshot{hashes: map[string]string{}}
	if s.cfg.Gravity.Enabled {
		for comp, ep := range gravityEndpoints {
			if !s.gravityComponentEnabled(comp) {
				continue
			}
			obj, err := s.primary.GetJSON(ctx, ep.path)
			if err != nil {
				return nil, err
			}
			delete(obj, "took")
			delete(obj, "processed")
			stripItemFields(obj, ep.ignore)
			snap.hashes[comp] = hashJSON(obj)
		}
	}
	if s.cfg.Settings.Enabled {
		cfg, err := s.primary.GetConfig(ctx)
		if err != nil {
			return nil, err
		}
		leaves, missing := flattenSettings(cfg, s.cfg.Settings.Include, s.cfg.Settings.Exclude)
		if len(missing) > 0 {
			return nil, fmt.Errorf("settings.include paths not found on primary: %s", strings.Join(missing, ", "))
		}
		snap.settings = leaves
		snap.hashes[compSettings] = hashJSON(leaves)
	}
	return snap, nil
}

func (s *Syncer) gravityComponentEnabled(comp string) bool {
	g := s.cfg.Gravity
	switch comp {
	case compGroups:
		return g.Groups
	case compAdlists:
		return g.Adlists
	case compDomains:
		return g.Domainlist
	case compClients:
		return g.Clients
	}
	return false
}

func (s *Syncer) syncTarget(ctx context.Context, t *target, snap *snapshot) error {
	full := s.cfg.FullSyncInterval > 0 && s.now().Sub(t.lastFull) >= s.cfg.FullSyncInterval
	changed := func(comp string) bool {
		h, ok := snap.hashes[comp]
		return ok && (full || t.synced[comp] != h)
	}
	log := s.log.With("secondary", t.api.BaseURL())
	var errs []error

	// Gravity: groups, adlists, domains, clients via Teleporter.
	var gravityComps []string
	for _, c := range []string{compGroups, compAdlists, compDomains, compClients} {
		if changed(c) {
			gravityComps = append(gravityComps, c)
		}
	}
	if len(gravityComps) > 0 {
		if err := s.importGravity(ctx, t, snap, gravityComps, log); err != nil {
			errs = append(errs, fmt.Errorf("gravity import: %w", err))
		} else {
			for _, c := range gravityComps {
				t.synced[c] = snap.hashes[c]
			}
		}
	}
	if t.gravityPending {
		if err := s.rebuildGravity(ctx, t, log); err != nil {
			errs = append(errs, fmt.Errorf("gravity rebuild (will retry): %w", err))
		}
	}

	// Settings: diff against the secondary's live config and PATCH the difference.
	if changed(compSettings) {
		if err := s.syncSettings(ctx, t, snap, log); err != nil {
			errs = append(errs, fmt.Errorf("settings: %w", err))
		} else {
			t.synced[compSettings] = snap.hashes[compSettings]
		}
	}

	// Advance the full-sync timer even if something failed: failed parts are
	// not recorded in t.synced, so they are retried next run anyway. Keeping
	// the timer back would re-import (and restart FTL) on every run.
	if full {
		t.lastFull = s.now()
	}
	if len(gravityComps) == 0 && !changed(compSettings) && !t.gravityPending {
		log.Debug("already in sync")
	}
	return errors.Join(errs...)
}

// importGravity imports the primary's Teleporter archive into t. The import
// always restarts FTL on the secondary, so it then waits for it to come back.
func (s *Syncer) importGravity(ctx context.Context, t *target, snap *snapshot, comps []string, log *slog.Logger) error {
	log.Info("syncing gravity", "changed", strings.Join(comps, ","))
	if s.dryRun {
		log.Info("dry run: would import teleporter archive")
		return nil
	}
	if snap.archive == nil {
		archive, err := s.primary.ExportTeleporter(ctx)
		if err != nil {
			return err
		}
		snap.archive = archive
	}
	g := s.cfg.Gravity
	opts := pihole.ImportOptions{
		Config:     false, // pihole.toml is handled by the settings sync, never wholesale
		DHCPLeases: false,
		Gravity: pihole.GravityImport{
			Group:             g.Groups,
			Adlist:            g.Adlists,
			AdlistByGroup:     g.Adlists && g.Groups,
			Domainlist:        g.Domainlist,
			DomainlistByGroup: g.Domainlist && g.Groups,
			Client:            g.Clients,
			ClientByGroup:     g.Clients && g.Groups,
		},
	}
	if err := t.api.ImportTeleporter(ctx, snap.archive, opts); err != nil {
		return err
	}
	// From here on the import has been applied; don't report it as failed
	// (that would import again next run and restart FTL again).
	for _, c := range comps {
		if c == compAdlists && g.RunGravity {
			t.gravityPending = true
		}
	}
	log.Info("gravity tables imported, waiting for FTL to restart")
	if err := t.api.WaitReady(ctx); err != nil {
		log.Warn("secondary not ready after import; later steps may fail and will be retried", "err", err)
	}
	return nil
}

// rebuildGravity runs Update Gravity on t so newly imported adlists are downloaded.
func (s *Syncer) rebuildGravity(ctx context.Context, t *target, log *slog.Logger) error {
	if s.dryRun {
		log.Info("dry run: would rebuild gravity")
		t.gravityPending = false
		return nil
	}
	log.Info("adlists changed, rebuilding gravity on secondary (this can take a while)")
	start := s.now()
	if err := t.api.UpdateGravity(ctx); err != nil {
		return err
	}
	t.gravityPending = false
	log.Info("gravity rebuilt", "took", s.now().Sub(start).Round(time.Second))
	return nil
}

func (s *Syncer) syncSettings(ctx context.Context, t *target, snap *snapshot, log *slog.Logger) error {
	cfg, err := t.api.GetConfig(ctx)
	if err != nil {
		return err
	}
	have, _ := flattenSettings(cfg, s.cfg.Settings.Include, s.cfg.Settings.Exclude)
	changed, patch := settingsDiff(snap.settings, have)
	if len(changed) == 0 {
		log.Debug("settings already match")
		return nil
	}
	log.Info("syncing settings", "keys", strings.Join(changed, ","))
	if s.dryRun {
		log.Info("dry run: would PATCH /api/config", "keys", len(changed))
		return nil
	}
	if err := t.api.PatchConfig(ctx, patch); err != nil {
		return fmt.Errorf("%w (if a key is set by an FTLCONF_ environment variable on the secondary, add it to settings.exclude)", err)
	}
	log.Info("settings updated", "keys", len(changed))
	// Some keys (e.g. upstream servers) make FTL restart; wait so the next
	// run does not hit it mid-restart.
	if err := t.api.WaitReady(ctx); err != nil {
		log.Warn("secondary not ready after settings change", "err", err)
	}
	return nil
}

// stripItemFields removes volatile fields from every object inside the
// top-level arrays of obj (e.g. obj["lists"][i]["number"]).
func stripItemFields(obj map[string]any, fields []string) {
	if len(fields) == 0 {
		return
	}
	for _, v := range obj {
		arr, ok := v.([]any)
		if !ok {
			continue
		}
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				for _, f := range fields {
					delete(m, f)
				}
			}
		}
	}
}

// hashJSON hashes v's JSON encoding. encoding/json sorts map keys, so equal
// content gives equal hashes. Arrays are sorted by their encoding so that
// ordering differences do not count as changes.
func hashJSON(v any) string {
	b, _ := json.Marshal(canonical(v))
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func canonical(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = canonical(val)
		}
		return out
	case []any:
		enc := make([]string, len(x))
		for i, val := range x {
			b, _ := json.Marshal(canonical(val))
			enc[i] = string(b)
		}
		sort.Strings(enc)
		out := make([]any, len(enc))
		for i, e := range enc {
			out[i] = json.RawMessage(e)
		}
		return out
	default:
		return v
	}
}
