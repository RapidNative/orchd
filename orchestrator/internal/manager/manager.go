// Package manager is the control-plane brain: it provisions projects and their
// workloads, mints credentials, assigns routes, and owns the wake/scale-to-zero
// lifecycle. All instance lifecycle is keyed by workload ID; the gateway resolves
// a hostname to a workload via the route table, then calls EnsureRunning.
package manager

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tinbase/tinbase-cloud/orchestrator/internal/backup"
	"github.com/tinbase/tinbase-cloud/orchestrator/internal/config"
	"github.com/tinbase/tinbase-cloud/orchestrator/internal/events"
	"github.com/tinbase/tinbase-cloud/orchestrator/internal/metrics"
	"github.com/tinbase/tinbase-cloud/orchestrator/internal/runtime"
	"github.com/tinbase/tinbase-cloud/orchestrator/internal/store"
	"github.com/tinbase/tinbase-cloud/orchestrator/internal/template"
)

// ErrBackupsDisabled is returned when a backup operation is requested but no
// backup store is configured.
var ErrBackupsDisabled = errors.New("backups not configured")

// deltaBackupExclude are derived/regenerable directories left out of workload
// backups, so a backup captures only the user's files (and tinbase data) — the
// delta. Deps come from npm install (local) or the image (prod), never a backup.
var deltaBackupExclude = []string{
	"node_modules", ".git", "dist", "build", ".next", ".expo", ".cache", ".turbo",
}
var ErrImagesUnsupported = errors.New("image management not supported by this runtime")

type Manager struct {
	cfg     config.Config
	store   store.Store
	rt      runtime.Runtime
	backups backup.Store // nil when backups are disabled

	mem     *events.MemorySink // activity feed (always on)
	sink    events.Sink        // fan-out sink (mem + optional webhook)
	metrics metrics.Sink       // metrics publish target

	mu        sync.Mutex
	live      map[string]*liveInstance // workloadID -> running instance
	refLocks  map[string]*sync.Mutex   // per-workload wake serialization
	hostLocks map[string]*sync.Mutex   // per-host reprovision-on-miss serialization
	// provisions holds each in-flight first boot so a delete can cancel it
	// (provision_cancel.go).
	provisions map[string]*provisionRun
	// deleting counts the deletes in progress per workload; a wake or boot that
	// finishes meanwhile discards its container instead of going live.
	deleting map[string]int
	// bootSlots bounds concurrent first boots (cfg.ProvisionConcurrency); nil
	// when uncapped.
	bootSlots chan struct{}
	// hosts the reprovision receiver answered 404 for, and when (reprovision.go)
	unknownHosts map[string]time.Time
	wakeChecks   map[string]*wakeCheck // project@latest-image -> the wake check asked for it (wake_check.go)

	// activityPersist coalesces LastActiveAt writes: projectID -> when it was last
	// persisted, so a warm project's LRU clock is flushed at most once per window.
	activityPersist map[string]time.Time

	// unowned records when the reaper first noticed a workload that is running
	// but has no live entry — an instance that outlived the orchd process that
	// started it. There is no request history for those, so the timestamp is
	// the grace period's start rather than a real lastSeen.
	unowned map[string]time.Time

	// backupRuns is the scheduler's memory (schedule.go): the last failed dump
	// of each database, and the newest backup of each tar-backed workload.
	backupRuns *backupRuns

	portMu sync.Mutex // serializes host-port allocation (port-addressing mode)

	// keyRepairTried remembers workloads whose key minting we already attempted
	// and failed, so a boot path does not re-run a multi-attempt mint (with its
	// backoff) on every single wake when minting is genuinely unavailable.
	keyRepairTried sync.Map // workload id -> time of last attempt

	// buildLocks serializes image builds per template. Two concurrent builds
	// of one template raced their deps extraction into the same versioned dir
	// and nested node_modules inside itself (2026-08-10, v39) — the request
	// being killed doesn't kill a build (WithoutCancel), so retries overlap.
	buildLocks sync.Map // template name -> *sync.Mutex
}

type liveInstance struct {
	addr      string
	lastSeen  time.Time
	startedAt time.Time // when this instance (re)started; the gateway's startup window
}

// WorkloadSpec describes a workload to create within a project.
type WorkloadSpec struct {
	Preset       string // optional: resolves Type/Image/Port/Name from the catalog
	Type         runtime.WorkloadType
	Name         string            // role within the project ("" = primary, else "api"/"web"/...)
	Image        string            // optional image override
	Port         int               // optional container port override
	MemoryMB     int               // optional memory cap override (0 = type default)
	CPUs         float64           // optional CPU cap override (0 = type default)
	Template     string            // template name (local template mode)
	ImageVersion string            // if set, boot from this frozen image version (v1, v2, …) of Template
	Workspace    string            // orchd.json workspace name within the template
	Env          map[string]string // user-injected environment variables
	SeedDelta    map[string][]byte // files to overlay on the base at seed (path -> raw bytes)
	SeedDeleted  []string          // base paths to remove at seed (tombstones)
	JWTSecret    string            // tinbase types: use this secret instead of minting one
	// RestoreFile is a fetched dump (see CreateOptions.RestoreBackup) moved into
	// the workload's data dir before its first boot; RestoreBackup is its id.
	RestoreFile   string
	RestoreBackup string
}

// CreateOptions are what a caller re-creating a project carries over from the
// project it replaces.
type CreateOptions struct {
	// JWTSecret is given to the project's database (tinbase-project) workloads
	// instead of a new one. A database re-created from its predecessor's dump
	// then keeps that one's secret: tokens signed with it (the app's keys, its
	// users' sessions) stay valid, and its vault, keyed by it, still decrypts.
	JWTSecret string
	// RestoreBackup is a dump backup the project's database starts from, in
	// place of the seed: it is in the data dir before the first boot, tinbase
	// loads it before it opens the database, and the database is not routed
	// until that boot answered. A re-created project then never serves an empty
	// database, which is the gap a restore after create left open: someone
	// signed up in it, and the restore was refused from then on (2026-12-11).
	RestoreBackup string
}

// ErrBadRestoreBackup refuses a create whose restore_backup can't be used. Nothing
// was created: the caller may create without it and restore afterwards.
var ErrBadRestoreBackup = errors.New("restore_backup")

// minJWTSecret is the shortest secret accepted from a caller (HS256 keys, as
// Supabase requires).
const minJWTSecret = 32

// ErrBadJWTSecret refuses a caller's JWT secret shorter than minJWTSecret.
var ErrBadJWTSecret = fmt.Errorf("jwt_secret must be at least %d characters", minJWTSecret)

// withCreateOptions applies opts to specs.
func withCreateOptions(specs []WorkloadSpec, opts []CreateOptions) ([]WorkloadSpec, error) {
	for _, o := range opts {
		if o.JWTSecret == "" {
			continue
		}
		if len(o.JWTSecret) < minJWTSecret {
			return nil, ErrBadJWTSecret
		}
		for i := range specs {
			// The type as registerWorkload resolves it: explicit, else the
			// preset's, else tinbase.
			t := specs[i].Type
			if p, ok := Catalog[specs[i].Preset]; ok && t == "" {
				t = p.Type
			}
			if t == "" || t == runtime.WorkloadTinbaseProject {
				specs[i].JWTSecret = o.JWTSecret
			}
		}
	}
	return specs, nil
}

// preset is a named workload template so the API/UI can ask for "expo"/"vite"/
// "api"/"tinbase" without spelling out image + port each time.
type preset struct {
	Type  runtime.WorkloadType
	Name  string
	Image string // empty = driver default (tinbase image)
	Port  int    // 0 = driver default (54321)
}

// Catalog is the built-in workload catalog. tinbase uses the driver default
// image/port; the RapidNative runners are their own images listening on 8080.
var Catalog = map[string]preset{
	"tinbase": {Type: runtime.WorkloadTinbaseProject, Name: "", Image: "", Port: 0},
	"expo":    {Type: runtime.WorkloadRapidNativeDev, Name: "app", Image: "rn-expo:dev", Port: 8080},
	"vite":    {Type: runtime.WorkloadRapidNativeDev, Name: "web", Image: "rn-vite:dev", Port: 8080},
	"api":     {Type: runtime.WorkloadRapidNativeDev, Name: "api", Image: "rn-api:dev", Port: 8080},
}

func New(cfg config.Config, st store.Store, rt runtime.Runtime) *Manager {
	m := &Manager{
		cfg:             cfg,
		store:           st,
		rt:              rt,
		mem:             events.NewMemorySink(500),
		live:            make(map[string]*liveInstance),
		refLocks:        make(map[string]*sync.Mutex),
		provisions:      make(map[string]*provisionRun),
		deleting:        make(map[string]int),
		hostLocks:       make(map[string]*sync.Mutex),
		unknownHosts:    make(map[string]time.Time),
		wakeChecks:      make(map[string]*wakeCheck),
		activityPersist: make(map[string]time.Time),
		unowned:         make(map[string]time.Time),
		backupRuns:      newBackupRuns(),
	}
	if cfg.ProvisionConcurrency > 0 {
		m.bootSlots = make(chan struct{}, cfg.ProvisionConcurrency)
	}
	m.applyBackupSettings() // build the backup store from persisted settings (or default)
	m.applyWebhookSettings()
	m.applyMetricsSettings()
	m.seedRegions()
	m.seedTemplates()
	return m
}

// ---- metrics ----

func (m *Manager) buildMetricsSink(t store.MetricsTarget) metrics.Sink {
	switch t.Type {
	case "log":
		return metrics.LogSink{}
	case "http":
		if t.URL != "" {
			return metrics.NewHTTPSink(t.URL)
		}
	}
	return metrics.NopSink{}
}

func (m *Manager) applyMetricsSettings() {
	s := m.buildMetricsSink(m.store.GetSettings().Metrics)
	m.mu.Lock()
	m.metrics = s
	m.mu.Unlock()
}

func (m *Manager) metricsSink() metrics.Sink {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.metrics
}

func (m *Manager) GetMetricsTarget() store.MetricsTarget { return m.store.GetSettings().Metrics }

func (m *Manager) SetMetricsTarget(t store.MetricsTarget) error {
	s := m.store.GetSettings()
	s.Metrics = t
	if err := m.store.SetSettings(s); err != nil {
		return err
	}
	m.applyMetricsSettings()
	return nil
}

// Snapshot computes a fleet snapshot from the store (cheap).
func (m *Manager) Snapshot() metrics.Snapshot {
	wls := m.store.ListWorkloads("")
	running, suspended, mem := 0, 0, 0
	for _, w := range wls {
		switch w.State {
		case runtime.StateRunning:
			running++
			mem += w.MemoryMB
		case runtime.StateSuspended:
			suspended++
		}
	}
	return metrics.Snapshot{
		Time: time.Now().UTC(), Projects: len(m.store.ListProjects()),
		Workloads: len(wls), Running: running, Suspended: suspended, MemMBAllocated: mem,
	}
}

// RunMetricsPublisher publishes a snapshot on the configured interval.
func (m *Manager) RunMetricsPublisher(ctx context.Context) {
	interval := m.cfg.MetricsInterval
	if interval <= 0 {
		interval = 60 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.metricsSink().Publish(m.Snapshot())
		}
	}
}

// ---- regions ----

func (m *Manager) seedRegions() {
	if len(m.store.ListRegions()) > 0 {
		return
	}
	id := slug(m.cfg.Region)
	if id == "" {
		id = "local"
	}
	_ = m.store.PutRegion(&store.Region{ID: id, Name: m.cfg.Region, IsDefault: true, CreatedAt: time.Now()})
}

func (m *Manager) ListRegions() []*store.Region { return m.store.ListRegions() }

// ---- API keys (control-plane credentials with roles) ----

func hashKey(k string) string {
	s := sha256.Sum256([]byte(k))
	return hex.EncodeToString(s[:])
}

// CreateAPIKey mints a key with a role and returns the plaintext ONCE. Only the
// hash is persisted.
func (m *Manager) CreateAPIKey(name, role string) (*store.APIKey, string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, "", fmt.Errorf("key name required")
	}
	if role != "admin" && role != "readonly" {
		role = "readonly"
	}
	raw, err := newSecret()
	if err != nil {
		return nil, "", err
	}
	key := "tbk_" + raw
	id, err := newRef()
	if err != nil {
		return nil, "", err
	}
	ak := &store.APIKey{ID: id, Name: name, Role: role, Hash: hashKey(key), CreatedAt: time.Now()}
	if err := m.store.PutAPIKey(ak); err != nil {
		return nil, "", err
	}
	m.emit("apikey.created", "", "", name+" ("+role+")")
	out := *ak
	out.Hash = ""
	return &out, key, nil
}

// ListAPIKeys lists keys with hashes stripped.
func (m *Manager) ListAPIKeys() []*store.APIKey {
	keys := m.store.ListAPIKeys()
	for _, k := range keys {
		k.Hash = ""
	}
	return keys
}

func (m *Manager) DeleteAPIKey(id string) error {
	if err := m.store.DeleteAPIKey(id); err != nil {
		return err
	}
	m.emit("apikey.deleted", "", "", id)
	return nil
}

// ValidateStoredKey returns the role for a presented key if it matches a stored
// one (constant-time), else ok=false.
func (m *Manager) ValidateStoredKey(presented string) (string, bool) {
	if presented == "" {
		return "", false
	}
	h := hashKey(presented)
	for _, ak := range m.store.ListAPIKeys() {
		if subtle.ConstantTimeCompare([]byte(ak.Hash), []byte(h)) == 1 {
			return ak.Role, true
		}
	}
	return "", false
}

func (m *Manager) defaultRegionID() string {
	regions := m.store.ListRegions()
	for _, rg := range regions {
		if rg.IsDefault {
			return rg.ID
		}
	}
	if len(regions) > 0 {
		return regions[0].ID
	}
	return slug(m.cfg.Region)
}

func (m *Manager) CreateRegion(name, dockerHost string) (*store.Region, error) {
	name = strings.TrimSpace(name)
	id := slug(name)
	if id == "" {
		return nil, fmt.Errorf("valid region name required")
	}
	if _, err := m.store.GetRegion(id); err == nil {
		return nil, fmt.Errorf("region %q already exists", id)
	}
	rg := &store.Region{
		ID: id, Name: name, DockerHost: dockerHost,
		IsDefault: len(m.store.ListRegions()) == 0, CreatedAt: time.Now(),
	}
	if err := m.store.PutRegion(rg); err != nil {
		return nil, err
	}
	m.emit("region.created", "", "", id)
	return rg, nil
}

func (m *Manager) DeleteRegion(id string) error {
	rg, err := m.store.GetRegion(id)
	if err != nil {
		return err
	}
	if rg.IsDefault {
		return fmt.Errorf("cannot delete the default region; set another default first")
	}
	if err := m.store.DeleteRegion(id); err != nil {
		return err
	}
	m.emit("region.deleted", "", "", id)
	return nil
}

func (m *Manager) SetDefaultRegion(id string) error {
	if _, err := m.store.GetRegion(id); err != nil {
		return err
	}
	for _, rg := range m.store.ListRegions() {
		want := rg.ID == id
		if rg.IsDefault != want {
			rg.IsDefault = want
			_ = m.store.PutRegion(rg)
		}
	}
	return nil
}

// slug lowercases a name and turns runs of non-alphanumerics into single dashes.
func slug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case b.Len() > 0 && !prevDash:
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// ---- events / activity ----

func (m *Manager) emit(evType, projectID, workloadID, msg string) {
	m.mu.Lock()
	sink := m.sink
	m.mu.Unlock()
	if sink == nil {
		return
	}
	sink.Emit(events.Event{
		ID: events.NewID(), Time: time.Now().UTC(), Type: evType,
		ProjectID: projectID, WorkloadID: workloadID, Message: msg,
	})
}

func (m *Manager) applyWebhookSettings() {
	wh := m.store.GetSettings().Webhook
	m.mu.Lock()
	if wh.URL != "" {
		m.sink = events.NewMultiSink(m.mem, events.NewWebhookSink(wh.URL, wh.APIKey))
	} else {
		m.sink = m.mem
	}
	m.mu.Unlock()
}

// Events returns up to n recent activity events, newest first.
func (m *Manager) Events(n int) []events.Event { return m.mem.Recent(n) }

// GetWebhook / SetWebhook manage the event webhook URL.
// GetInstanceName returns this deployment's operator-chosen name (may be empty).
func (m *Manager) GetInstanceName() string { return m.store.GetSettings().InstanceName }

// SetInstanceName sets this deployment's display name (e.g. "tinbase cloud").
func (m *Manager) SetInstanceName(name string) error {
	s := m.store.GetSettings()
	s.InstanceName = strings.TrimSpace(name)
	return m.store.SetSettings(s)
}

// GetRegistry returns the container registry prefix `push` re-tags under.
func (m *Manager) GetRegistry() string { return m.store.GetSettings().Registry }

// SetRegistry sets the container registry prefix (e.g. "ghcr.io/acme").
func (m *Manager) SetRegistry(prefix string) error {
	s := m.store.GetSettings()
	s.Registry = strings.TrimSpace(prefix)
	return m.store.SetSettings(s)
}

func (m *Manager) GetWebhook() string { return m.store.GetSettings().Webhook.URL }

// GetWebhookConfig returns the full webhook config (URL + API key).
func (m *Manager) GetWebhookConfig() store.Webhook { return m.store.GetSettings().Webhook }

// SetWebhook sets the event/reprovision webhook URL and API key.
func (m *Manager) SetWebhook(url, apiKey string) error {
	s := m.store.GetSettings()
	s.Webhook.URL = url
	s.Webhook.APIKey = apiKey
	if err := m.store.SetSettings(s); err != nil {
		return err
	}
	m.applyWebhookSettings()
	return nil
}

// GetLRUKeepMax returns the resident-project ceiling for the eviction reaper
// (0 = eviction disabled; orchd never deletes a project on its own).
func (m *Manager) GetLRUKeepMax() int { return m.store.GetSettings().LRUKeepMax }

// SetLRUKeepMax sets the resident-project ceiling. 0 disables eviction.
func (m *Manager) SetLRUKeepMax(n int) error {
	if n < 0 {
		n = 0
	}
	s := m.store.GetSettings()
	s.LRUKeepMax = n
	return m.store.SetSettings(s)
}

// SetProjectLastActive advances a project's LRU clock to t. Monotonic — it never
// moves the clock backwards, so an out-of-order activity note can't clobber a
// fresher one. Internal: the clock is driven only by signals orchd observes
// itself (gateway requests, file writes, wake/suspend), never set externally.
func (m *Manager) SetProjectLastActive(id string, t time.Time) error {
	p, err := m.store.GetProject(id)
	if err != nil {
		return err
	}
	if !t.After(p.LastActiveAt) {
		return nil
	}
	p.LastActiveAt = t
	return m.store.PutProject(p)
}

// noteProjectActivity records that a project served a request — the LRU clock.
// This is the SAME signal scale-to-zero uses (a gateway request keeps a workload
// from suspending), now persisted so eviction ranks by real last use, not
// creation time. force persists immediately (wake/suspend); otherwise the write
// is coalesced to at most once per LRUActivityCoalesce window, so the per-request
// hot path is a map check, not a store flush. The persist runs off the request
// goroutine.
func (m *Manager) noteProjectActivity(projectID string, force bool) {
	if projectID == "" {
		return
	}
	now := time.Now()
	m.mu.Lock()
	persist := shouldPersistActivity(m.activityPersist[projectID], now, m.cfg.LRUActivityCoalesce, force)
	if persist {
		m.activityPersist[projectID] = now
	}
	m.mu.Unlock()
	if persist {
		go func() { _ = m.SetProjectLastActive(projectID, now) }()
	}
}

// shouldPersistActivity decides whether a per-request activity note is flushed:
// always on force (wake/suspend), otherwise only once the coalesce window since
// the last flush has elapsed.
func shouldPersistActivity(lastPersist, now time.Time, window time.Duration, force bool) bool {
	return force || now.Sub(lastPersist) >= window
}

// backupStore returns the current backup store (nil = disabled), guarded so it
// can be swapped at runtime when the target is reconfigured.
func (m *Manager) backupStore() backup.Store {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.backups
}

func (m *Manager) buildBackupStore(t store.BackupTarget) (backup.Store, error) {
	switch t.Type {
	case "s3":
		s3, err := backup.NewS3Store(t.Endpoint, t.Bucket, t.Region, t.Prefix, t.AccessKey, t.SecretKey)
		if err != nil {
			return nil, err
		}
		// Archives already on local disk stay listed, restorable and pruned
		// until retention drops them; new ones go to S3.
		if m.cfg.BackupDir != "" {
			if fi, err := os.Stat(m.cfg.BackupDir); err == nil && fi.IsDir() {
				if local, err := backup.NewLocalStore(m.cfg.BackupDir); err == nil {
					return backup.NewMultiStore(s3, local), nil
				}
			}
		}
		return s3, nil
	default: // "local" or unset
		if m.cfg.BackupDir == "" {
			return nil, nil // backups disabled
		}
		return backup.NewLocalStore(m.cfg.BackupDir)
	}
}

// ErrBackupTargetFromConfig refuses an API change to a target set in config.
var ErrBackupTargetFromConfig = errors.New("the backup target is set by ORCHD_BACKUP_S3_* in orchd's config; change it there")

// configBackupTarget is the target ORCHD_BACKUP_S3_* sets, if its bucket is.
func (m *Manager) configBackupTarget() (store.BackupTarget, bool) {
	c := m.cfg
	if c.BackupS3Bucket == "" {
		return store.BackupTarget{}, false
	}
	return store.BackupTarget{Type: "s3", Endpoint: c.BackupS3Endpoint, Bucket: c.BackupS3Bucket, Region: c.BackupS3Region,
		Prefix: c.BackupS3Prefix, AccessKey: c.BackupS3AccessKey, SecretKey: c.BackupS3SecretKey}, true
}

func (m *Manager) applyBackupSettings() {
	t := m.GetBackupTarget()
	bs, err := m.buildBackupStore(t)
	if err != nil {
		log.Printf("backup store (%s) invalid: %v; falling back to local", t.Type, err)
		bs, _ = m.buildBackupStore(store.BackupTarget{Type: "local"})
	}
	m.mu.Lock()
	m.backups = bs
	m.mu.Unlock()
}

// GetBackupTarget returns the backup target: config's, else the persisted one.
func (m *Manager) GetBackupTarget() store.BackupTarget {
	if t, ok := m.configBackupTarget(); ok {
		return t
	}
	return m.store.GetSettings().Backup
}

// SetBackupTarget validates and persists a new backup target, then swaps the
// live backup store to it. Refused while config sets the target.
func (m *Manager) SetBackupTarget(t store.BackupTarget) error {
	if _, ok := m.configBackupTarget(); ok {
		return ErrBackupTargetFromConfig
	}
	bs, err := m.buildBackupStore(t) // validates the config by constructing it
	if err != nil {
		return err
	}
	s := m.store.GetSettings()
	s.Backup = t
	if err := m.store.SetSettings(s); err != nil {
		return err
	}
	m.mu.Lock()
	m.backups = bs
	m.mu.Unlock()
	return nil
}

// templatePath resolves a template name to its local folder: Settings first,
// then ORCHD_TEMPLATE_<NAME>. Empty if unknown.
func (m *Manager) templatePath(name string) string {
	if name == "" {
		return ""
	}
	if t := m.store.GetSettings().Templates; t != nil {
		if p := t[name]; p != "" {
			return p
		}
	}
	return os.Getenv("ORCHD_TEMPLATE_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_")))
}

// seedTemplates auto-registers every subdir of cfg.TemplatesDir that has an
// orchd.json, so bundled example templates are available on a fresh clone
// without manual setup. It never overwrites a template a user already set.
func (m *Manager) seedTemplates() {
	if m.cfg.TemplatesDir == "" {
		return
	}
	entries, err := os.ReadDir(m.cfg.TemplatesDir)
	if err != nil {
		return
	}
	existing := m.store.GetSettings().Templates
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(m.cfg.TemplatesDir, e.Name())
		if prev, ok := existing[e.Name()]; ok {
			// A user-registered path wins — unless it no longer exists (the repo
			// was moved or renamed), in which case a stale entry would fail every
			// provision. Re-point it at the bundled copy.
			if _, err := os.Stat(filepath.Join(prev, template.FileName)); err == nil {
				continue
			}
			log.Printf("template %s: registered path is gone (%s), re-pointing", e.Name(), prev)
		}
		if _, err := os.Stat(filepath.Join(dir, template.FileName)); err != nil {
			continue // not a template
		}
		if err := m.SetTemplate(e.Name(), dir); err == nil {
			log.Printf("template seeded: %s -> %s", e.Name(), dir)
		}
	}
}

// GetTemplates returns the configured template name->path map.
func (m *Manager) GetTemplates() map[string]string { return m.store.GetSettings().Templates }

// ---- template base (served + browsable) ----

func (m *Manager) TemplateManifest(name string) (*template.Manifest, error) {
	p := m.templatePath(name)
	if p == "" {
		return nil, fmt.Errorf("template %q not configured", name)
	}
	return template.Load(p)
}

func (m *Manager) templateExcludes(name string) (string, []string, error) {
	p := m.templatePath(name)
	if p == "" {
		return "", nil, fmt.Errorf("template %q not configured", name)
	}
	man, err := template.Load(p)
	if err != nil {
		return p, nil, nil // still browsable even without a valid manifest
	}
	return p, man.BackupExclude, nil
}

func (m *Manager) TemplateFiles(name string) ([]string, error) {
	p, ex, err := m.templateExcludes(name)
	if err != nil {
		return nil, err
	}
	return template.ListFiles(p, ex)
}

func (m *Manager) TemplateFile(name, rel string) ([]byte, error) {
	p, _, err := m.templateExcludes(name)
	if err != nil {
		return nil, err
	}
	return template.ReadFile(p, rel)
}

func (m *Manager) TemplateBundle(name string, w io.Writer) error {
	p, ex, err := m.templateExcludes(name)
	if err != nil {
		return err
	}
	return template.Bundle(p, ex, w)
}

// ---- live workload filesystem (the materialized base + delta) ----

func (m *Manager) WorkloadFiles(id string) ([]string, error) {
	w, err := m.store.GetWorkload(id)
	if err != nil {
		return nil, err
	}
	return template.ListFiles(w.DataDir, deltaBackupExclude)
}

func (m *Manager) WorkloadFile(id, rel string) ([]byte, error) {
	w, err := m.store.GetWorkload(id)
	if err != nil {
		return nil, err
	}
	return template.ReadFile(w.DataDir, rel)
}

// WriteWorkloadFile writes into the running workload's tree. The dev server's
// file watcher picks it up (HMR). No reboot.
func (m *Manager) WriteWorkloadFile(id, rel string, content []byte) error {
	w, err := m.store.GetWorkload(id)
	if err != nil {
		return err
	}
	if err := template.WriteFile(w.DataDir, rel, content); err != nil {
		return err
	}
	m.notifyContainerWrite(w, rel, content)
	m.noteProjectActivity(w.ProjectID, false) // a file write = the project is in use (editor sync)
	return nil
}

// notifyContainerWrite re-writes a just-written file through the workload's
// running container so in-namespace watchers see the event (host-side writes
// to a bind mount generate no inotify inside gVisor — dev servers would only
// pick the change up on restart). Best-effort: the host file is the source of
// truth, and a stopped/suspended workload crawls the tree fresh on boot.
func (m *Manager) notifyContainerWrite(w *store.Workload, rel string, content []byte) {
	cw, ok := m.rt.(interface {
		WriteFileInContainer(context.Context, string, string, []byte) error
	})
	if !ok {
		return
	}
	// Wake-on-write (microVM workloads): a suspended guest owns its filesystem,
	// so the write must happen INSIDE a live VM — resume it, apply the write,
	// let the dev server rebuild; the reaper re-suspends later. The gate must
	// be EnsureRunning, NOT the live map: an out-of-band suspend (reaper race,
	// operator tooling) leaves the map stale, and writing into a dead VM's
	// namespace fails with "no route to host" (the exact first-pilot bug).
	// EnsureRunning is cheap when already running (status check + touch).
	// Docker workloads keep the old contract (host bind mount is the source
	// of truth; only live containers get the inotify nudge).
	fcOwned := false
	if mx, ok := m.rt.(interface{ KnowsMicroVM(string) bool }); ok {
		fcOwned = mx.KnowsMicroVM(w.ID)
	}
	if fcOwned {
		if _, err := m.EnsureRunning(context.Background(), w.ID); err != nil {
			log.Printf("wake-on-write %s: %v", w.ID, err)
			return
		}
	} else if !m.isLive(w.ID) {
		return
	}
	if err := cw.WriteFileInContainer(context.Background(), w.ID, m.containerPathFor(w, rel), content); err != nil {
		log.Printf("container write-through %s %s: %v", w.ID, rel, err)
	}
}

// containerPathFor maps a DataDir-relative path to where the running
// container sees it: workspace files live under the AppMount (the mount its
// dev server watches); everything else is under the /data volume.
func (m *Manager) containerPathFor(w *store.Workload, rel string) string {
	wsDir, appMount, _, _ := m.workspaceMount(w)
	if appMount != "" && wsDir != "" && strings.HasPrefix(rel, wsDir+"/") {
		return appMount + "/" + strings.TrimPrefix(rel, wsDir+"/")
	}
	if appMount != "" && wsDir == "" {
		return appMount + "/" + rel
	}
	return "/data/" + rel
}

func (m *Manager) isLive(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.live[id]
	return ok
}

func (m *Manager) DeleteWorkloadFile(id, rel string) error {
	w, err := m.store.GetWorkload(id)
	if err != nil {
		return err
	}
	if err := template.DeleteFile(w.DataDir, rel); err != nil {
		return err
	}
	if cd, ok := m.rt.(interface {
		DeleteFileInContainer(context.Context, string, string) error
	}); ok && m.isLive(w.ID) {
		if err := cd.DeleteFileInContainer(context.Background(), w.ID, m.containerPathFor(w, rel)); err != nil {
			log.Printf("container delete-through %s %s: %v", w.ID, rel, err)
		}
	}
	return nil
}

// FileOp is one entry of a batch file mutation: a write (Content) or a delete.
type FileOp struct {
	Path    string
	Content []byte
	Delete  bool
}

// ApplyWorkloadFiles applies a batch of file writes/deletes to a workload's
// data dir sequentially, stopping at the first failure. Writes are idempotent,
// so a caller can safely retry the whole batch. Returns counts applied.
func (m *Manager) ApplyWorkloadFiles(id string, ops []FileOp) (written, deleted int, err error) {
	w, err := m.store.GetWorkload(id)
	if err != nil {
		return 0, 0, err
	}
	for _, op := range ops {
		if op.Delete {
			if err := template.DeleteFile(w.DataDir, op.Path); err != nil {
				return written, deleted, fmt.Errorf("delete %q: %w", op.Path, err)
			}
			deleted++
			continue
		}
		if err := template.WriteFile(w.DataDir, op.Path, op.Content); err != nil {
			return written, deleted, fmt.Errorf("write %q: %w", op.Path, err)
		}
		m.notifyContainerWrite(w, op.Path, op.Content)
		written++
	}
	if written > 0 || deleted > 0 {
		m.noteProjectActivity(w.ProjectID, false) // file sync = the project is in use
	}
	return written, deleted, nil
}

// rebootWorkload recreates a workload's instance (stop -> create), picking up
// the current spec — new env, etc. Serialized per workload via refLock.
func (m *Manager) rebootWorkload(ctx context.Context, w *store.Workload) error {
	// Boot survives caller cancellation (a dropped request must not abort a
	// docker run mid-flight and strand a half-created container).
	ctx = context.WithoutCancel(ctx)
	rl := m.refLock(w.ID)
	rl.Lock()
	defer rl.Unlock()
	// Shut it down the way a suspend does before removing it. rt.Stop alone is
	// `docker rm -f`: Postgres is killed mid-write and the new instance replays
	// its WAL, which took one database 2.5 minutes (and the readiness wait gave
	// up first).
	if st, _ := m.rt.Status(ctx, w.ID); st == runtime.StateRunning {
		_ = m.rt.Suspend(ctx, w.ID)
	}
	_ = m.rt.Stop(ctx, w.ID)
	m.forget(w.ID)
	inst, err := m.rt.Create(ctx, m.specFor(w))
	if err != nil {
		_ = m.store.SetWorkloadState(w.ID, runtime.StateFailed)
		return fmt.Errorf("reboot: %w", err)
	}
	if !m.goLiveUnlessDeleted(w, inst.Addr, "reboot") {
		return fmt.Errorf("reboot %s: deleted while it booted: %w", w.ID, store.ErrNotFound)
	}
	_ = m.store.SetWorkloadState(w.ID, runtime.StateRunning)
	return nil
}

// RestartWorkload recreates a workload (also the way to refresh its env).
func (m *Manager) RestartWorkload(ctx context.Context, workloadID string) error {
	w, err := m.store.GetWorkload(workloadID)
	if err != nil {
		return err
	}
	if err := m.rebootWorkload(ctx, w); err != nil {
		return err
	}
	m.emit("workload.restarted", w.ProjectID, workloadID, "")
	return nil
}

// StopWorkload suspends a workload (scale to zero) — the "pause".
func (m *Manager) StopWorkload(ctx context.Context, workloadID string) error {
	w, err := m.store.GetWorkload(workloadID)
	if err != nil {
		return err
	}
	rl := m.refLock(workloadID)
	rl.Lock()
	defer rl.Unlock()
	if err := m.rt.Suspend(ctx, workloadID); err != nil {
		return err
	}
	_ = m.store.SetWorkloadState(workloadID, runtime.StateSuspended)
	m.forget(workloadID)
	m.emit("workload.stopped", w.ProjectID, workloadID, "")
	return nil
}

// StartWorkload boots a suspended/stopped workload — the "play".
func (m *Manager) StartWorkload(ctx context.Context, workloadID string) error {
	ctx = context.WithoutCancel(ctx) // boot survives caller cancellation
	w, err := m.store.GetWorkload(workloadID)
	if err != nil {
		return err
	}
	rl := m.refLock(workloadID)
	rl.Lock()
	defer rl.Unlock()
	if st, _ := m.rt.Status(ctx, workloadID); st == runtime.StateRunning {
		return nil
	}
	inst, err := m.rt.Start(ctx, m.specFor(w))
	if err != nil {
		_ = m.store.SetWorkloadState(workloadID, runtime.StateFailed)
		return fmt.Errorf("start: %w", err)
	}
	if !m.goLiveUnlessDeleted(w, inst.Addr, "start") {
		return fmt.Errorf("start %s: deleted while it booted: %w", workloadID, store.ErrNotFound)
	}
	_ = m.store.SetWorkloadState(workloadID, runtime.StateRunning)
	m.emit("workload.started", w.ProjectID, workloadID, "")
	return nil
}

// forEachWorkload runs fn over every workload of a project, returning the first error.
func (m *Manager) forEachWorkload(projectID string, fn func(id string) error) error {
	if _, err := m.store.GetProject(projectID); err != nil {
		return err
	}
	var firstErr error
	for _, w := range m.store.ListWorkloads(projectID) {
		if err := fn(w.ID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// StartProject / StopProject / RestartProject apply the action to every workload.
func (m *Manager) StartProject(ctx context.Context, id string) error {
	return m.forEachWorkload(id, func(w string) error { return m.StartWorkload(ctx, w) })
}
func (m *Manager) StopProject(ctx context.Context, id string) error {
	return m.forEachWorkload(id, func(w string) error { return m.StopWorkload(ctx, w) })
}
func (m *Manager) RestartProject(ctx context.Context, id string) error {
	return m.forEachWorkload(id, func(w string) error { return m.RestartWorkload(ctx, w) })
}

// SetWorkloadEnv replaces a workload's injected env and reboots it to apply.
func (m *Manager) SetWorkloadEnv(ctx context.Context, workloadID string, env map[string]string) error {
	w, err := m.store.GetWorkload(workloadID)
	if err != nil {
		return err
	}
	w.Env = env
	if err := m.store.PutWorkload(w); err != nil {
		return err
	}
	if err := m.rebootWorkload(ctx, w); err != nil {
		return err
	}
	m.emit("workload.env_updated", w.ProjectID, workloadID, "")
	return nil
}

// ErrImageMismatch: the requested image cannot run this workload (no such
// version of its template, or the version has no image for its workspace).
var ErrImageMismatch = errors.New("image does not fit this workload")

// SetWorkloadImage moves a workload to another frozen image version of its
// template. Nothing else changes: /data (the workspace tree and, for a dev
// workload, everything the app wrote) is remounted as is, and sibling
// workloads (its database) are untouched.
//
// A running workload is recreated on the new image now. A suspended one is
// left asleep: the docker driver recreates a container whose image differs
// from its spec on the next wake (DockerDriver.Start), so moving a fleet does
// not boot it. Returns "unchanged", "restarted" or "next_wake".
func (m *Manager) SetWorkloadImage(ctx context.Context, workloadID, version string) (string, error) {
	w, err := m.store.GetWorkload(workloadID)
	if err != nil {
		return "", err
	}
	if w.Template == "" || w.ImageVer == "" {
		return "", fmt.Errorf("%w: workload %s is not booted from a frozen image", ErrImageMismatch, workloadID)
	}
	if w.ImageVer == version {
		return "unchanged", nil
	}
	im, err := m.store.GetImage(w.Template, version)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %v", ErrImageMismatch, store.ImageID(w.Template, version), err)
	}
	fits := false
	for _, iw := range im.Workloads {
		if iw.Workspace == w.Workspace {
			fits = true
			break
		}
	}
	if !fits {
		return "", fmt.Errorf("%w: %s has no %q workspace", ErrImageMismatch, store.ImageID(w.Template, version), w.Workspace)
	}
	running := false
	if st, _ := m.rt.Status(ctx, workloadID); st == runtime.StateRunning {
		running = true
	}
	from := w.ImageVer
	w.ImageVer = version
	if err := m.store.PutWorkload(w); err != nil {
		return "", err
	}
	m.emit("workload.image_updated", w.ProjectID, workloadID, from+" -> "+version)
	if !running {
		return "next_wake", nil
	}
	if err := m.rebootWorkload(ctx, w); err != nil {
		return "", err
	}
	return "restarted", nil
}

// SetProjectEnv replaces a project's env (injected into every workload) and
// restarts its workloads to apply.
func (m *Manager) SetProjectEnv(ctx context.Context, projectID string, env map[string]string) error {
	p, err := m.store.GetProject(projectID)
	if err != nil {
		return err
	}
	p.Env = env
	if err := m.store.PutProject(p); err != nil {
		return err
	}
	m.emit("project.env_updated", projectID, "", "")
	return m.RestartProject(ctx, projectID)
}

// GetProjectEnv returns a project's injected env.
func (m *Manager) GetProjectEnv(projectID string) (map[string]string, error) {
	p, err := m.store.GetProject(projectID)
	if err != nil {
		return nil, err
	}
	return p.Env, nil
}

// SetTemplate registers (or, with an empty path, removes) a template path.
func (m *Manager) SetTemplate(name, path string) error {
	s := m.store.GetSettings()
	if s.Templates == nil {
		s.Templates = map[string]string{}
	}
	if strings.TrimSpace(path) == "" {
		delete(s.Templates, name)
	} else {
		s.Templates[name] = path
	}
	return m.store.SetSettings(s)
}

// CreateFromTemplate provisions a project whose workloads come from a template's
// orchd.json: one workload per manifest entry, each running its workspace on its
// own port (local) or from its image (prod).
func (m *Manager) CreateFromTemplate(ctx context.Context, tmplName, projName, regionID string, delta map[string][]byte, deleted []string, opts ...CreateOptions) (*store.Project, []*store.Workload, error) {
	path := m.templatePath(tmplName)
	if path == "" {
		return nil, nil, fmt.Errorf("template %q is not configured (add it in Settings)", tmplName)
	}
	man, err := template.Load(path)
	if err != nil {
		return nil, nil, fmt.Errorf("template %q: %w", tmplName, err)
	}
	primary := man.PrimaryName()
	specs := make([]WorkloadSpec, 0, len(man.Workloads))
	for _, w := range man.Workloads {
		s := WorkloadSpec{Template: tmplName, Workspace: w.Name, Name: w.Name, Image: w.Image, Env: w.Env, SeedDelta: delta, SeedDeleted: deleted}
		if w.Kind == "tinbase" {
			s.Type = runtime.WorkloadTinbaseProject
		} else {
			s.Type = runtime.WorkloadRapidNativeDev
			// The container port was never set on the template path — masked in
			// production because everything boots from frozen images, but a
			// template boot on the docker driver published the tinbase default
			// (54321) against a workspace image listening on 8080.
			s.Port = w.Port
			if s.Port == 0 {
				if w.Kind == "static" {
					s.Port = 80
				} else {
					s.Port = 8080
				}
			}
			s.MemoryMB, s.CPUs = w.MemoryMB, w.CPUs
		}
		if w.Name == primary {
			s.Name = "" // primary owns the bare <ref>.<base> route
		}
		specs = append(specs, s)
	}
	if projName == "" {
		projName = man.Name
	}
	return m.CreateProject(ctx, projName, regionID, specs, opts...)
}

// CreateFromImage provisions a project from a frozen image (template@version):
// same workload shape as the template, but each workload restores from the
// image's tarball (local) or runs the versioned container tag (prod), rather than
// the live template. A caller-supplied delta still overlays on top.
func (m *Manager) CreateFromImage(ctx context.Context, tmplName, version, projName, regionID string, delta map[string][]byte, deleted []string, opts ...CreateOptions) (*store.Project, []*store.Workload, error) {
	im, err := m.store.GetImage(tmplName, version)
	if err != nil {
		return nil, nil, fmt.Errorf("image %s: %w", store.ImageID(tmplName, version), err)
	}

	// Prefer the workload shape frozen into the image (self-describing, works for
	// imported images with no template folder); fall back to the live template
	// manifest for older images built before shapes were stored.
	shape := im.Workloads
	if len(shape) == 0 {
		if path := m.templatePath(tmplName); path != "" {
			if man, lerr := template.Load(path); lerr == nil {
				shape = imageWorkloads(man)
			}
		}
	}
	if len(shape) == 0 {
		return nil, nil, fmt.Errorf("image %s has no workload shape and template %q is not available", store.ImageID(tmplName, version), tmplName)
	}

	primary := imagePrimaryName(shape)
	specs := make([]WorkloadSpec, 0, len(shape))
	for _, w := range shape {
		s := WorkloadSpec{Template: tmplName, ImageVersion: version, Workspace: w.Workspace, Name: w.Name, Image: w.Image, Port: w.Port, Env: w.Env, MemoryMB: w.MemoryMB, CPUs: w.CPUs, SeedDelta: delta, SeedDeleted: deleted}
		if w.Kind == "tinbase" {
			s.Type = runtime.WorkloadTinbaseProject
		} else {
			s.Type = runtime.WorkloadRapidNativeDev
			if s.Port == 0 {
				// Legacy image (built before ports were frozen): synthesized
				// workspace images listen on 8080 (node) / 80 (static).
				if w.Kind == "static" {
					s.Port = 80
				} else {
					s.Port = 8080
				}
			}
		}
		if w.Name == primary {
			s.Name = ""
		}
		specs = append(specs, s)
	}
	if projName == "" {
		projName = tmplName
	}
	return m.CreateProject(ctx, projName, regionID, specs, opts...)
}

// CreateProject creates a project grouping and provisions its workloads. With no
// specs it defaults to a single primary tinbase workload, preserving the simple
// "one project, one backend" case.
func (m *Manager) CreateProject(ctx context.Context, name, regionID string, specs []WorkloadSpec, opts ...CreateOptions) (*store.Project, []*store.Workload, error) {
	if len(specs) == 0 {
		specs = []WorkloadSpec{{Type: runtime.WorkloadTinbaseProject}}
	}
	specs, err := withCreateOptions(specs, opts)
	if err != nil {
		return nil, nil, err
	}
	// The backup is fetched before anything is registered, so a backup that
	// can't be had fails the create cleanly instead of leaving a project behind.
	cleanup, err := m.fetchRestoreBackup(specs, opts)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()
	if regionID == "" {
		regionID = m.defaultRegionID()
	} else if _, err := m.store.GetRegion(regionID); err != nil {
		return nil, nil, fmt.Errorf("region %q: %w", regionID, err)
	}
	ref, err := newRef()
	if err != nil {
		return nil, nil, err
	}
	proj := &store.Project{ID: ref, Name: name, Region: regionID, CreatedAt: time.Now()}
	if err := m.store.PutProject(proj); err != nil {
		return nil, nil, err
	}

	// Two-phase create: register every workload (record + route + materialized
	// tree) before booting any, so env interpolation can resolve references in
	// both directions — a workload booting first still sees siblings registered
	// after it in the manifest.
	var created []*store.Workload
	for _, ws := range specs {
		w, err := m.registerWorkload(proj.ID, ws)
		if err != nil {
			return proj, created, fmt.Errorf("workload %q: %w", ws.Name, err)
		}
		created = append(created, w)
	}
	for _, w := range created {
		m.startProvision(w.ID)
	}
	m.emit("project.created", proj.ID, "", name)
	return proj, created, nil
}

// AddWorkload provisions one workload into an existing project: mint credentials
// (tinbase types), allocate a data dir, assign a route, and boot it.
func (m *Manager) AddWorkload(ctx context.Context, projectID string, ws WorkloadSpec) (*store.Workload, error) {
	w, err := m.registerWorkload(projectID, ws)
	if err != nil {
		return nil, err
	}
	// Provision in the background so a slow first boot (npm install for a heavy
	// template workspace, an image pull, tinbase initdb) doesn't block the create
	// call. The workload starts "provisioning" and flips to running/failed; the
	// admin polls state. Synchronous errors in registration still return.
	m.startProvision(w.ID)
	return m.store.GetWorkload(w.ID)
}

// registerWorkload records a workload without booting it: mint credentials
// (tinbase types), allocate a data dir, assign the default route, and
// materialize a template tree. Booting is the caller's job (provision), which
// lets CreateProject register a whole project before the first boot.
func (m *Manager) registerWorkload(projectID string, ws WorkloadSpec) (*store.Workload, error) {
	proj, err := m.store.GetProject(projectID)
	if err != nil {
		return nil, err
	}
	// Resolve a preset (explicit fields still win if set).
	if ws.Preset != "" {
		p, ok := Catalog[ws.Preset]
		if !ok {
			return nil, fmt.Errorf("unknown preset %q", ws.Preset)
		}
		if ws.Type == "" {
			ws.Type = p.Type
		}
		if ws.Name == "" {
			ws.Name = p.Name
		}
		if ws.Image == "" {
			ws.Image = p.Image
		}
		if ws.Port == 0 {
			ws.Port = p.Port
		}
	}
	if ws.Type == "" {
		ws.Type = runtime.WorkloadTinbaseProject
	}

	wid, err := newRef()
	if err != nil {
		return nil, err
	}
	secret := ws.JWTSecret
	if secret == "" {
		if secret, err = newSecret(); err != nil {
			return nil, err
		}
	}

	var anon, svc string
	if ws.Type == runtime.WorkloadTinbaseProject {
		if anon, svc = m.mintKeys(secret); anon == "" || svc == "" {
			// Not fatal — the workload still provisions and EnsureKeys repairs
			// it before anything reads the values — but it must be visible.
			log.Printf("workload %s (%s): key minting failed; will be repaired on demand", wid, ws.Name)
		}
	}

	// Resource caps: explicit override wins, else default by workload type.
	mem, cpus := ws.MemoryMB, ws.CPUs
	if mem == 0 || cpus == 0 {
		dMem, dCPUs := m.defaultLimits(ws.Type)
		if mem == 0 {
			mem = dMem
		}
		if cpus == 0 {
			cpus = dCPUs
		}
	}

	w := &store.Workload{
		ID:        wid,
		ProjectID: proj.ID,
		Type:      ws.Type,
		Name:      ws.Name,
		Image:     ws.Image,
		Port:      ws.Port,
		HostPort:  m.allocHostPort(),
		Template:  ws.Template,
		ImageVer:  ws.ImageVersion,
		Workspace: ws.Workspace,
		Env:       ws.Env,
		MemoryMB:  mem,
		CPUs:      cpus,
		State:     runtime.StateProvisioning,
		DataDir:   filepath.Join(m.cfg.DataRoot, "projects", proj.ID, wid),
		JWTSecret: secret,
		AnonKey:   anon,
		SvcKey:    svc,
		CreatedAt: time.Now(),
	}
	if err := m.store.PutWorkload(w); err != nil {
		return nil, err
	}

	// Assign the default route. Key is <ref> for the primary workload,
	// <ref>-<name> for named ones; it drives both the subdomain (<key>.<base>)
	// and the subroute (/w/<key>). Additional routes can be attached via AddRoute.
	key := m.keyFor(proj.ID, ws.Name)
	host := key + "." + m.cfg.BaseDomain
	if err := m.store.PutRoute(&store.Route{Host: host, Key: key, WorkloadID: wid, CreatedAt: time.Now()}); err != nil {
		return nil, err
	}

	// Materialize a template workload's working tree now (base copy + delta), and
	// mark it seeded so the driver runs it as-is. Fast (file copy); the slow part
	// (npm install) stays in the async boot below.
	m.materializeWorkload(w, ws.SeedDelta, ws.SeedDeleted)

	if ws.RestoreFile != "" {
		// After the tree, before the boot: tinbase loads it instead of seeding.
		dst := filepath.Join(w.DataDir, dumpRestoreFile)
		err := os.MkdirAll(filepath.Dir(dst), 0o755)
		if err == nil {
			err = os.Rename(ws.RestoreFile, dst)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: placing %s: %v", ErrBadRestoreBackup, ws.RestoreBackup, err)
		}
		w.StartedFrom = ws.RestoreBackup
		if err := m.store.PutWorkload(w); err != nil {
			return nil, err
		}
		log.Printf("create %s (%s): database starts from %s", wid, proj.Name, ws.RestoreBackup)
	}

	m.emit("workload.created", proj.ID, wid, ws.Name)

	return m.store.GetWorkload(wid)
}

// materializeWorkload builds a workload's working tree from its pristine
// source — a frozen image tarball (boot-from-image) or the live template dir
// (boot-from-template) — with a delta overlaid. Shared by registration and
// reset. Best-effort: materialize errors are logged, and the boot surfaces
// the real failure.
func (m *Manager) materializeWorkload(w *store.Workload, delta map[string][]byte, deleted []string) {
	if w.Template == "" {
		return
	}
	var err error
	seeded := true
	if w.ImageVer != "" {
		if im, gerr := m.store.GetImage(w.Template, w.ImageVer); gerr != nil {
			err = fmt.Errorf("image %s: %w", store.ImageID(w.Template, w.ImageVer), gerr)
		} else if im.Tarball != "" {
			err = template.MaterializeFromTar(im.Tarball, w.DataDir, delta, deleted)
		} else {
			// Docker-only (imported) image: no tree to restore. The docker
			// driver runs the registry image, which carries its own files.
			seeded = false
		}
	} else if base := m.templatePath(w.Template); base != "" {
		var excl []string
		if man, lerr := template.Load(base); lerr == nil {
			excl = man.BackupExclude
		}
		err = template.Materialize(base, w.DataDir, excl, delta, deleted)
	}
	if err != nil {
		log.Printf("materialize %s: %v", w.ID, err)
	} else if seeded {
		_ = os.WriteFile(filepath.Join(w.DataDir, ".orchd-seeded"), []byte("ok\n"), 0o644)
	}
}

// provision boots a freshly-created workload in the background, updating its
// state to running or failed. Serialized per workload via refLock. ctx is
// cancelled when the workload is deleted mid-boot (startProvision).
func (m *Manager) provision(ctx context.Context, workloadID string) {
	rl := m.refLock(workloadID)
	rl.Lock()
	defer rl.Unlock()
	if ctx.Err() != nil {
		return // deleted while waiting for the lock
	}
	w, err := m.store.GetWorkload(workloadID)
	if err != nil {
		return // deleted before provisioning ran
	}
	release, ok := m.acquireBootSlot(ctx, workloadID)
	if !ok {
		return // deleted while queued for a slot; nothing was started
	}
	defer release()
	inst, err := m.rt.Create(ctx, m.specFor(w))
	if ctx.Err() != nil {
		// Deleted mid-boot. docker may have created the container before the
		// CLI was killed, or the boot may have finished just now: remove it,
		// and record nothing for a workload that is going away.
		log.Printf("provision %s: cancelled, the workload is being deleted", workloadID)
		m.discardBoot(w)
		return
	}
	if err != nil {
		log.Printf("provision %s: %v", workloadID, err)
		if w.StartedFrom != "" {
			// tinbase refuses to start when the load fails and keeps the archive,
			// so nothing serves an empty database; the next start tries again.
			log.Printf("create %s: starting from %s FAILED: %v", workloadID, w.StartedFrom, err)
		}
		_ = m.store.SetWorkloadState(workloadID, runtime.StateFailed)
		m.emit("workload.failed", w.ProjectID, workloadID, err.Error())
		return
	}
	if !m.markLiveUnlessDeleted(workloadID, inst.Addr) {
		m.discardBoot(w)
		return
	}
	_ = m.store.SetWorkloadState(workloadID, runtime.StateRunning)
	if w.StartedFrom != "" {
		log.Printf("create %s: started from %s, up %s after create", workloadID, w.StartedFrom, time.Since(w.CreatedAt).Round(time.Second))
		m.emit("backup.restored", w.ProjectID, workloadID, w.StartedFrom)
	}
}

// AddRoute attaches an additional hostname to a workload (e.g. a custom domain).
func (m *Manager) AddRoute(host, workloadID string) error {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return fmt.Errorf("host required")
	}
	if _, err := m.store.GetWorkload(workloadID); err != nil {
		return err
	}
	if r, err := m.store.GetRouteByHost(host); err == nil && r.WorkloadID != workloadID {
		return fmt.Errorf("host %q already routes to another workload", host)
	}
	if err := m.store.PutRoute(&store.Route{Host: host, Key: host, WorkloadID: workloadID, CreatedAt: time.Now()}); err != nil {
		return err
	}
	w, _ := m.store.GetWorkload(workloadID)
	m.emit("route.added", projectOf(w), workloadID, host)
	return nil
}

// RemoveRoute detaches a hostname.
func (m *Manager) RemoveRoute(host string) error {
	host = strings.ToLower(strings.TrimSpace(host))
	r, err := m.store.GetRouteByHost(host)
	if err != nil {
		return err
	}
	if err := m.store.DeleteRoute(host); err != nil {
		return err
	}
	w, _ := m.store.GetWorkload(r.WorkloadID)
	m.emit("route.removed", projectOf(w), r.WorkloadID, host)
	return nil
}

func projectOf(w *store.Workload) string {
	if w == nil {
		return ""
	}
	return w.ProjectID
}

// ResolveHost maps a request hostname to its workload via the route table.
func (m *Manager) ResolveHost(host string) (*store.Workload, error) {
	r, err := m.store.GetRouteByHost(host)
	if err != nil {
		return nil, err
	}
	return m.store.GetWorkload(r.WorkloadID)
}

// ResolveKey maps a subroute key to its workload via the route table.
func (m *Manager) ResolveKey(key string) (*store.Workload, error) {
	r, err := m.store.GetRouteByKey(key)
	if err != nil {
		return nil, err
	}
	return m.store.GetWorkload(r.WorkloadID)
}

// EnsureRunning returns the address to proxy to for a workload, waking a
// suspended/stopped one on demand. The gateway hot path.
// ErrBackupNotLoaded: the database failed while loading the backup it was
// given, and that backup is still in its data dir. A request does not boot it
// again: the boot would only repeat the load, for the whole restore wait, while
// holding the lock a restore needs. On 2026-12-16 a stack created from a
// truncated backup was booted five minutes at a time by each queued request,
// and the restore sent to repair it waited 15 minutes and gave up. A restore
// or a reset replaces the data dir and boots it themselves.
var ErrBackupNotLoaded = errors.New("its backup failed to load; restore or reset it")

func backupNotLoaded(w *store.Workload) bool {
	if w == nil || w.State != runtime.StateFailed || w.DataDir == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(w.DataDir, dumpRestoreFile))
	return err == nil && !fi.IsDir()
}

func (m *Manager) EnsureRunning(ctx context.Context, workloadID string) (string, error) {
	// The gateway passes the request context; a canceled proxy request must
	// not abort the wake it triggered (the next request needs that instance).
	ctx = context.WithoutCancel(ctx)
	w, err := m.store.GetWorkload(workloadID)
	if err != nil {
		return "", err
	}

	rl := m.refLock(workloadID)
	rl.Lock()
	defer rl.Unlock()

	m.mu.Lock()
	li, ok := m.live[workloadID]
	m.mu.Unlock()
	if ok {
		if st, _ := m.rt.Status(ctx, workloadID); st == runtime.StateRunning {
			m.touch(workloadID)
			m.noteProjectActivity(w.ProjectID, false) // per-request LRU clock (coalesced)
			return li.addr, nil
		}
	}

	if m.isDeleting(workloadID) {
		return "", fmt.Errorf("wake %s: being deleted: %w", workloadID, store.ErrNotFound)
	}
	// Read again under the lock: this request may have queued behind the boot
	// that just failed.
	if cur, gerr := m.store.GetWorkload(workloadID); gerr == nil {
		w = cur
	}
	if backupNotLoaded(w) {
		return "", fmt.Errorf("wake %s: %w", workloadID, ErrBackupNotLoaded)
	}
	inst, err := m.rt.Start(ctx, m.specFor(w))
	if err != nil {
		return "", fmt.Errorf("wake %s: %w", workloadID, err)
	}
	// A delete that ran while this wake booted has already stopped the
	// container it knew about; this one started after (provision_cancel.go).
	if !m.goLiveUnlessDeleted(w, inst.Addr, "wake") {
		return "", fmt.Errorf("wake %s: deleted while it booted: %w", workloadID, store.ErrNotFound)
	}
	_ = m.store.SetWorkloadState(workloadID, runtime.StateRunning)
	m.noteProjectActivity(w.ProjectID, true) // refresh LRU clock on wake
	return inst.Addr, nil
}

func (m *Manager) Touch(workloadID string) { m.touch(workloadID) }

// StartedAt is when a live workload's instance last started; zero when it
// isn't live.
func (m *Manager) StartedAt(workloadID string) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	if li, ok := m.live[workloadID]; ok {
		return li.startedAt
	}
	return time.Time{}
}

// Stats returns a live resource snapshot for a workload's instance.
func (m *Manager) Stats(ctx context.Context, workloadID string) (runtime.Stats, error) {
	if _, err := m.store.GetWorkload(workloadID); err != nil {
		return runtime.Stats{}, err
	}
	return m.rt.Stats(ctx, workloadID)
}

// Logs returns the last `tail` lines of a workload's output.
func (m *Manager) Logs(ctx context.Context, workloadID string, tail int) (string, error) {
	if _, err := m.store.GetWorkload(workloadID); err != nil {
		return "", err
	}
	return m.rt.Logs(ctx, workloadID, tail)
}

// ---- image management ----

// ImagesSupported reports whether the active runtime driver can manage container
// images (DockerDriver yes, LocalDriver no).
func (m *Manager) ImagesSupported() bool {
	_, ok := m.rt.(runtime.ImageManager)
	return ok
}

// dockerHostForRegion resolves a region id to its docker_host. An empty regionID
// means the default region; empty result means the local daemon.
func (m *Manager) dockerHostForRegion(regionID string) (string, error) {
	if regionID == "" {
		regionID = m.defaultRegionID()
	}
	if regionID == "" {
		return "", nil // no regions configured: local daemon
	}
	rg, err := m.store.GetRegion(regionID)
	if err != nil {
		return "", err
	}
	return rg.DockerHost, nil
}

// ListImages lists the container images available on a region's Docker host.
func (m *Manager) ListImages(ctx context.Context, regionID string) ([]runtime.ImageInfo, error) {
	im, ok := m.rt.(runtime.ImageManager)
	if !ok {
		return nil, ErrImagesUnsupported
	}
	host, err := m.dockerHostForRegion(regionID)
	if err != nil {
		return nil, err
	}
	return im.ListImages(ctx, host)
}

// PullImage pulls an image ref onto a region's Docker host, emits an event, and
// returns the CLI output.
func (m *Manager) PullImage(ctx context.Context, regionID, ref string) (string, error) {
	im, ok := m.rt.(runtime.ImageManager)
	if !ok {
		return "", ErrImagesUnsupported
	}
	host, err := m.dockerHostForRegion(regionID)
	if err != nil {
		return "", err
	}
	out, err := im.PullImage(ctx, host, ref)
	if err != nil {
		return out, err
	}
	m.emit("image.pulled", "", "", ref)
	return out, nil
}

// RemoveImage deletes an image from a region's Docker host and emits an event.
func (m *Manager) RemoveImage(ctx context.Context, regionID, ref string, force bool) error {
	im, ok := m.rt.(runtime.ImageManager)
	if !ok {
		return ErrImagesUnsupported
	}
	host, err := m.dockerHostForRegion(regionID)
	if err != nil {
		return err
	}
	if err := im.RemoveImage(ctx, host, ref, force); err != nil {
		return err
	}
	m.emit("image.removed", "", "", ref)
	return nil
}

// LastSeen reports when a running workload last served a request ("last box hit").
func (m *Manager) LastSeen(workloadID string) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if li, ok := m.live[workloadID]; ok {
		return li.lastSeen, true
	}
	return time.Time{}, false
}

// DeleteProject stops every workload in a project, removes all its records, and
// reclaims the project's on-disk data.
func (m *Manager) DeleteProject(ctx context.Context, projectID string) error {
	if _, err := m.store.GetProject(projectID); err != nil {
		return err
	}
	workloads := m.store.ListWorkloads(projectID)
	// Cancel boots still in flight before Stop, or they start their
	// containers after it (provision_cancel.go).
	ids := make([]string, 0, len(workloads))
	for _, w := range workloads {
		ids = append(ids, w.ID)
	}
	m.markDeleting(ids...)
	defer m.unmarkDeleting(ids...)
	m.cancelProvisions(ids...)
	for _, w := range workloads {
		_ = m.rt.Stop(ctx, w.ID)
		m.forget(w.ID)
		// Release driver-side state per workload, exactly like DeleteWorkload:
		// the deps overlay must unmount before reclaimPath recurses (the
		// 2026-08-09 orphaned-mount leak), docker volumes go, and microVM
		// clones/snapshots/namespaces are torn down (fc VMs leaked on project
		// deletion before this).
		runtime.RemoveWorkloadMounts(w.DataDir)
		if vr, ok := m.rt.(interface {
			RemoveVolumes(context.Context, string) error
		}); ok {
			_ = vr.RemoveVolumes(ctx, w.ID)
		}
	}
	if err := m.store.DeleteProject(projectID); err != nil {
		return err
	}
	m.reclaimPath(filepath.Join(m.cfg.DataRoot, "projects", projectID))
	for _, w := range workloads {
		m.pruneDeletedBackups(w)
	}
	m.emit("project.deleted", projectID, "", "")
	return nil
}

// DeleteWorkload stops and removes a single workload (routes + on-disk data).
func (m *Manager) DeleteWorkload(ctx context.Context, workloadID string) error {
	w, err := m.store.GetWorkload(workloadID)
	if err != nil {
		return err
	}
	m.markDeleting(workloadID) // a wake that finishes from here on discards its container
	defer m.unmarkDeleting(workloadID)
	m.cancelProvisions(workloadID) // before Stop, or a boot in flight starts its container after it
	_ = m.rt.Stop(ctx, workloadID)
	m.forget(workloadID)
	// Drop driver-side volumes too (the docker deps volume); suspend keeps
	// them, deletion should not leak them. The deps overlay must unmount
	// before reclaimPath recurses into the data dir.
	runtime.RemoveWorkloadMounts(w.DataDir)
	if vr, ok := m.rt.(interface {
		RemoveVolumes(context.Context, string) error
	}); ok {
		_ = vr.RemoveVolumes(ctx, workloadID)
	}
	if err := m.store.DeleteWorkload(workloadID); err != nil {
		return err
	}
	m.reclaimPath(w.DataDir)
	m.pruneDeletedBackups(w)
	m.emit("workload.deleted", w.ProjectID, workloadID, w.Name)
	return nil
}

// SetKeepWarm toggles always-on for a workload. Enabling boots it now and exempts
// it from scale-to-zero; disabling lets the reaper suspend it again when idle.
func (m *Manager) SetKeepWarm(ctx context.Context, workloadID string, enabled bool) error {
	w, err := m.store.GetWorkload(workloadID)
	if err != nil {
		return err
	}
	w.KeepWarm = enabled
	if err := m.store.PutWorkload(w); err != nil {
		return err
	}
	warm := "off"
	if enabled {
		warm = "on"
	}
	m.emit("workload.keepwarm", w.ProjectID, workloadID, warm)
	if enabled {
		if _, err := m.EnsureRunning(ctx, workloadID); err != nil {
			return err
		}
	}
	return nil
}

// WakeKeepWarm boots all always-on workloads (run at startup so they are up
// without waiting for a first request).
func (m *Manager) WakeKeepWarm(ctx context.Context) {
	for _, w := range m.store.ListWorkloads("") {
		if w.KeepWarm {
			if _, err := m.EnsureRunning(ctx, w.ID); err != nil {
				log.Printf("keepwarm wake %s: %v", w.ID, err)
			}
		}
	}
}

// ErrNotRunning is returned by RunningAddr for a workload that is suspended,
// stopped, or in the middle of waking or suspending.
var ErrNotRunning = errors.New("workload is not running")

// RunningAddr returns a running workload's address without the lookup counting
// as use: it never wakes the workload, and leaves both its idle timer and its
// project's LRU clock alone. EnsureRunning is the path for requests that are
// use; this one is for monitoring, which would otherwise keep every workload it
// polls awake and resident. A wake or suspend in progress reports ErrNotRunning
// rather than waiting for it.
func (m *Manager) RunningAddr(ctx context.Context, workloadID string) (string, error) {
	if _, err := m.store.GetWorkload(workloadID); err != nil {
		return "", err
	}
	rl := m.refLock(workloadID)
	if !rl.TryLock() {
		return "", ErrNotRunning
	}
	defer rl.Unlock()

	m.mu.Lock()
	li, ok := m.live[workloadID]
	m.mu.Unlock()
	if !ok {
		return "", ErrNotRunning
	}
	// The live map goes stale when something outside the reaper stops an
	// instance; the runtime has the final say.
	if st, _ := m.rt.Status(ctx, workloadID); st != runtime.StateRunning {
		return "", ErrNotRunning
	}
	return li.addr, nil
}

// ReapIdle suspends workloads idle longer than the configured timeout.
func (m *Manager) ReapIdle(ctx context.Context) {
	// IdleTimeout <= 0 disables scale-to-zero (everything stays warm). Required
	// whenever workloads are addressed by their own port (dev/local.sh port
	// mode), since those requests bypass the gateway — nothing would refresh
	// idleness, and a reaped workload would never be woken. Host-routed setups
	// (production, and dev/local.sh domain mode) can leave it on.
	if m.cfg.IdleTimeout <= 0 {
		return
	}
	now := time.Now()
	m.mu.Lock()
	var stale []string
	for id, li := range m.live {
		if now.Sub(li.lastSeen) > m.cfg.IdleTimeout {
			stale = append(stale, id)
		}
	}
	// Instances survive an orchd restart (that is the point — a deploy must not
	// drop tenants), but m.live does not. Anything running without a live entry
	// is therefore unreachable by the loop above and would stay up forever,
	// which is how a box ends up with days-old instances and no memory left.
	// Such a workload gets one idle interval of grace, so one still in use is
	// re-armed by its next request instead of being suspended out from under a
	// user; only then does it become reapable.
	for _, w := range m.store.ListWorkloads("") {
		if w.State != runtime.StateRunning {
			delete(m.unowned, w.ID)
			continue
		}
		if _, live := m.live[w.ID]; live {
			delete(m.unowned, w.ID)
			continue
		}
		first, seen := m.unowned[w.ID]
		if !seen {
			m.unowned[w.ID] = now
			continue
		}
		if now.Sub(first) > m.cfg.IdleTimeout {
			delete(m.unowned, w.ID)
			stale = append(stale, w.ID)
		}
	}
	m.mu.Unlock()

	// Suspending is not free — a microVM writes a memory snapshot, a container
	// gets a stop grace period — so a backlog (the first pass after a restart
	// can cover every workload on the box) runs a few at a time rather than
	// serially, which would take hours, or all at once, which would stall the
	// disk for everything still serving.
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, id := range stale {
		if w, err := m.store.GetWorkload(id); err == nil && w.KeepWarm {
			continue // always-on: never scale to zero
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			rl := m.refLock(id)
			rl.Lock()
			defer rl.Unlock()
			// A dump-backed database is dumped while it still runs; once stopped,
			// the dump is sealed as its exact contents (see dump.go).
			dumped := m.dumpBeforeSuspend(ctx, id)
			if err := m.rt.Suspend(ctx, id); err != nil {
				log.Printf("reap %s: %v", id, err)
				return
			}
			if dumped != nil {
				if err := sealDump(dumped); err != nil {
					log.Printf("dump %s: seal: %v", id, err)
				}
			}
			_ = m.store.SetWorkloadState(id, runtime.StateSuspended)
			m.forget(id)
			if w, err := m.store.GetWorkload(id); err == nil {
				m.noteProjectActivity(w.ProjectID, true) // stamp idle-time as the LRU clock
			}
		}(id)
	}
	wg.Wait()
}

func (m *Manager) RunReaper(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for tick := 0; ; tick++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if tick%20 == 0 { // every 10 minutes, starting with the first tick
				m.reconcileStates(ctx)
			}
			m.ReapIdle(ctx)
		}
	}
}

// reconcileStates marks running the workloads the store calls suspended or
// failed while their instance runs: a provision or restart whose readiness wait
// gave up before the instance came up, or a suspend that never took. Nothing
// reaps, backs up or counts toward the LRU what the store calls down, so such an
// instance stayed up for days. Marked running, it gets ReapIdle's grace interval
// for instances orchd does not own, and is then suspended (and dumped) normally.
// Returns how many it fixed.
func (m *Manager) reconcileStates(ctx context.Context) int {
	l, ok := m.rt.(interface {
		RunningRefs(context.Context) (map[string]bool, error)
	})
	if !ok {
		return 0
	}
	running, err := l.RunningRefs(ctx)
	if err != nil {
		log.Printf("reconcile: %v", err)
		return 0
	}
	n := 0
	for _, w := range m.store.ListWorkloads("") {
		if w.State == runtime.StateRunning || !running[w.ID] {
			continue
		}
		rl := m.refLock(w.ID)
		if !rl.TryLock() {
			continue // a wake, suspend or restart is under way; it sets the state
		}
		cur, err := m.store.GetWorkload(w.ID)
		if err == nil && cur.State != runtime.StateRunning {
			if st, _ := m.rt.Status(ctx, w.ID); st == runtime.StateRunning {
				_ = m.store.SetWorkloadState(w.ID, runtime.StateRunning)
				log.Printf("reconcile: %s was %s in the store but runs; marked running", w.ID, cur.State)
				n++
			}
		}
		rl.Unlock()
	}
	return n
}

func (m *Manager) Store() store.Store { return m.store }

// ---- backups ----

// BackupsEnabled reports whether a backup store is configured.
func (m *Manager) BackupsEnabled() bool { return m.backupStore() != nil }

// BackupWorkload snapshots a workload's data volume. A running workload is
// briefly suspended (graceful, so Postgres flushes) for a byte-consistent
// archive, then brought back.
func (m *Manager) BackupWorkload(ctx context.Context, workloadID string) (backup.Backup, error) {
	bk := m.backupStore()
	if bk == nil {
		return backup.Backup{}, ErrBackupsDisabled
	}
	w, err := m.store.GetWorkload(workloadID)
	if err != nil {
		return backup.Backup{}, err
	}
	rl := m.refLock(workloadID)
	rl.Lock()
	defer rl.Unlock()

	// A dump-backed database is dumped: in place, without pausing it, when
	// running; offline when stopped. Never as a tar of its data dir.
	if m.dumps(w.Type) {
		b, _, err := m.backupDump(ctx, w, true)
		if err != nil {
			return backup.Backup{}, err
		}
		return *b, nil
	}

	wasRunning := false
	if st, _ := m.rt.Status(ctx, workloadID); st == runtime.StateRunning {
		wasRunning = true
		_ = m.rt.Suspend(ctx, workloadID)
		_ = m.store.SetWorkloadState(workloadID, runtime.StateSuspended)
		m.forget(workloadID)
	}

	b, err := bk.Create(workloadID, w.DataDir, deltaBackupExclude)

	if wasRunning {
		if inst, e := m.rt.Start(ctx, m.specFor(w)); e == nil && m.goLiveUnlessDeleted(w, inst.Addr, "restart after backup") {
			_ = m.store.SetWorkloadState(workloadID, runtime.StateRunning)
		}
	}
	if err != nil {
		return backup.Backup{}, err
	}
	_ = bk.Retain(workloadID, m.cfg.BackupRetain)
	m.emit("backup.created", w.ProjectID, workloadID, b.ID)
	return b, nil
}

// StateBackupKey is the reserved "workload id" the control-plane state snapshot
// is stored under, so it lives alongside tenant backups in the same store.
const StateBackupKey = "_control-plane"

// BackupState snapshots the control-plane state directory (the project/workload
// index — JSON file or SQLite db) into the backup store, so the source of truth
// survives box loss. For SQLite it checkpoints the WAL first so the copy is
// consistent. Restoring is a manual op (fetch + extract) since it re-seeds the
// whole control plane.
func (m *Manager) BackupState(ctx context.Context) (backup.Backup, error) {
	bk := m.backupStore()
	if bk == nil {
		return backup.Backup{}, ErrBackupsDisabled
	}
	if cp, ok := m.store.(interface{ Checkpoint() error }); ok {
		if err := cp.Checkpoint(); err != nil {
			log.Printf("state checkpoint: %v", err)
		}
	}
	stateDir := filepath.Join(m.cfg.DataRoot, "state")
	b, err := bk.Create(StateBackupKey, stateDir, nil)
	if err != nil {
		return backup.Backup{}, err
	}
	_ = bk.Retain(StateBackupKey, m.cfg.BackupRetain)
	m.emit("state.backed_up", "", "", b.ID)
	return b, nil
}

// BackupProject snapshots every workload in a project (generic across workload
// types — a RapidNative project's runners and its tinbase backend alike).
func (m *Manager) BackupProject(ctx context.Context, projectID string) ([]backup.Backup, error) {
	if m.backupStore() == nil {
		return nil, ErrBackupsDisabled
	}
	if _, err := m.store.GetProject(projectID); err != nil {
		return nil, err
	}
	var out []backup.Backup
	var firstErr error
	for _, w := range m.store.ListWorkloads(projectID) {
		b, err := m.BackupWorkload(ctx, w.ID)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("backup %s: %v", w.ID, err)
			continue
		}
		out = append(out, b)
	}
	return out, firstErr
}

// ListBackups lists backups for a workload ("" = every workload).
func (m *Manager) ListBackups(workloadID string) ([]backup.Backup, error) {
	bk := m.backupStore()
	if bk == nil {
		return nil, ErrBackupsDisabled
	}
	return bk.List(workloadID)
}

// RestoreWorkload replaces a workload's data with a backup and boots it.
// ResetWorkload returns a workload to its pristine template/image state (with
// an optional fresh delta overlaid), keeping its identity intact: workload ID,
// JWT secret, minted keys, host port and routes are all untouched, so URLs a
// caller has stored stay valid. Same stop → wipe → re-materialize → boot shape
// as RestoreWorkload, sourcing from the template/image instead of a backup.
// Workloads with no template (plain tinbase) just get a wiped volume — a fresh
// initdb on boot.
func (m *Manager) ResetWorkload(ctx context.Context, workloadID string, delta map[string][]byte, deleted []string) error {
	ctx = context.WithoutCancel(ctx) // reset survives caller cancellation
	w, err := m.store.GetWorkload(workloadID)
	if err != nil {
		return err
	}
	// Before the lock: BackupWorkload takes the same one.
	if m.cfg.BackupBeforeReset && m.backsUp(w.Type) && m.BackupsEnabled() {
		if _, err := m.BackupWorkload(ctx, workloadID); err != nil {
			return fmt.Errorf("backup before reset failed, nothing was wiped: %w", err)
		}
	}
	rl := m.refLock(workloadID)
	rl.Lock()
	defer rl.Unlock()

	_ = m.rt.Stop(ctx, workloadID) // remove container so we can replace the volume
	m.forget(workloadID)

	_ = m.store.SetWorkloadSource(workloadID, "")
	m.reclaimPath(w.DataDir) // wipe current data (guarded within the data root)
	if err := os.MkdirAll(w.DataDir, 0o700); err != nil {
		return err
	}
	m.materializeWorkload(w, delta, deleted)

	inst, err := m.rt.Create(ctx, m.specFor(w))
	if err != nil {
		_ = m.store.SetWorkloadState(workloadID, runtime.StateFailed)
		return fmt.Errorf("boot after reset: %w", err)
	}
	if !m.goLiveUnlessDeleted(w, inst.Addr, "boot after reset") {
		return fmt.Errorf("boot after reset %s: deleted while it booted: %w", workloadID, store.ErrNotFound)
	}
	_ = m.store.SetWorkloadState(workloadID, runtime.StateRunning)
	m.emit("workload.reset", w.ProjectID, workloadID, "")
	return nil
}

// ResetProject resets every workload of a project to pristine state. Routes,
// keys and the project ref survive; data does not.
func (m *Manager) ResetProject(ctx context.Context, projectID string, delta map[string][]byte, deleted []string) error {
	if _, err := m.store.GetProject(projectID); err != nil {
		return err
	}
	if err := m.forEachWorkload(projectID, func(id string) error {
		return m.ResetWorkload(ctx, id, delta, deleted)
	}); err != nil {
		return err
	}
	m.emit("project.reset", projectID, "", "")
	return nil
}

func (m *Manager) RestoreWorkload(ctx context.Context, workloadID, backupID string) error {
	return m.RestoreWorkloadWith(ctx, workloadID, backupID, RestoreOptions{})
}

// RestoreOptions refreshes a restored workload's files in the same step.
type RestoreOptions struct {
	// RefreshFiles re-materializes the workload's template/image tree, with
	// Delta overlaid and Deleted removed, over the restored data before boot.
	// The backup supplies the data (anything the tree doesn't contain); the
	// tree supplies current code and config. This is how a caller restores
	// another workload's backup into a re-created one: the backup's copies of
	// files the caller has since changed would otherwise win.
	RefreshFiles bool
	Delta        map[string][]byte
	Deleted      []string
	// Force runs the restore even when this same restore (backup and files)
	// finished moments ago; see recentlyRestored.
	Force bool
}

// RestoreWorkloadWith restores a backup into a workload, optionally refreshing
// its files before boot, all under the workload's lock: nothing (file sync,
// another restore, the reaper) can land between the extract and the boot.
func (m *Manager) RestoreWorkloadWith(ctx context.Context, workloadID, backupID string, opts RestoreOptions) (err error) {
	ctx = context.WithoutCancel(ctx) // restore survives caller cancellation
	bk := m.backupStore()
	if bk == nil {
		return ErrBackupsDisabled
	}
	w, err := m.store.GetWorkload(workloadID)
	if err != nil {
		return err
	}
	rl := m.refLock(workloadID)
	rl.Lock()
	defer rl.Unlock()

	// The same restore asked for again shortly after it finished: the caller
	// stopped waiting (its HTTP timeout is shorter than a large restore's boot)
	// and is retrying. Running it again would wipe whatever the app has written
	// to the restored database since, so it is answered as done.
	if at, ok := recentlyRestored(w, backupID, opts, time.Now()); ok && !opts.Force {
		if st, _ := m.rt.Status(ctx, workloadID); st != runtime.StateFailed {
			if cur, gerr := m.store.GetWorkload(workloadID); gerr == nil && cur.State != runtime.StateFailed {
				log.Printf("restore %s from %s: already restored %s ago, nothing to do", workloadID, backupID, time.Since(at).Round(time.Second))
				return nil
			}
		}
	}

	// Logged at every exit: on 2026-12-11 a failed restore left no trace here,
	// and the caller's logs had aged out by the time anyone asked why.
	started := time.Now()
	log.Printf("restore %s from %s: starting", workloadID, backupID)
	defer func() {
		if err != nil {
			log.Printf("restore %s from %s: FAILED after %s: %v", workloadID, backupID, time.Since(started).Round(time.Second), err)
			return
		}
		log.Printf("restore %s from %s: done in %s", workloadID, backupID, time.Since(started).Round(time.Second))
	}()

	_ = m.rt.Stop(ctx, workloadID) // remove container so we can replace the volume
	m.forget(workloadID)
	// The state from before would stand for the whole load, minutes for a large
	// backup. A caller that stopped waiting has to tell "still loading" from
	// "failed" by it (the website counts and reports failed restores).
	// The backup is recorded too, so that caller can tell its restore went
	// through: a running database with this source holds it.
	_ = m.store.SetWorkloadSource(workloadID, backupID)

	m.reclaimPath(w.DataDir) // wipe current data (guarded within the data root)
	if err := os.MkdirAll(w.DataDir, 0o700); err != nil {
		_ = m.store.SetWorkloadState(workloadID, runtime.StateFailed)
		return err
	}
	if backup.KindOf(backupID) == backup.KindDump {
		// tinbase loads it on the boot below, before it opens the database.
		dst := filepath.Join(w.DataDir, dumpRestoreFile)
		err := os.MkdirAll(filepath.Dir(dst), 0o755)
		if err == nil {
			err = bk.Fetch(backupID, dst)
		}
		if err != nil {
			_ = m.store.SetWorkloadState(workloadID, runtime.StateFailed)
			return fmt.Errorf("restore: %w", err)
		}
	} else if err := bk.Restore(backupID, w.DataDir); err != nil {
		_ = m.store.SetWorkloadState(workloadID, runtime.StateFailed)
		return fmt.Errorf("restore: %w", err)
	}
	if opts.RefreshFiles || len(opts.Delta) > 0 || len(opts.Deleted) > 0 {
		m.materializeWorkload(w, opts.Delta, opts.Deleted)
	}
	inst, err := m.rt.Start(ctx, m.specFor(w))
	if err != nil {
		_ = m.store.SetWorkloadState(workloadID, runtime.StateFailed)
		return fmt.Errorf("boot after restore: %w", err)
	}
	if !m.goLiveUnlessDeleted(w, inst.Addr, "boot after restore") {
		return fmt.Errorf("boot after restore %s: deleted while it booted: %w", workloadID, store.ErrNotFound)
	}
	_ = m.store.SetWorkloadState(workloadID, runtime.StateRunning)
	noteRestored(w, backupID, opts, time.Now())
	m.emit("backup.restored", w.ProjectID, workloadID, backupID)
	return nil
}

// backsUp reports whether workloads of this type are backed up (see
// config.BackupTypes; none configured means every type).
func (m *Manager) backsUp(t runtime.WorkloadType) bool {
	if len(m.cfg.BackupTypes) == 0 {
		return true
	}
	for _, x := range m.cfg.BackupTypes {
		if x == string(t) {
			return true
		}
	}
	return false
}

// unchangedSinceBackup reports whether nothing in the workload's data dir
// (outside the directories backups leave out) was written after its newest
// backup, so another backup would hold the same bytes. No backup yet, or any
// error walking the dir, answers false: back it up.
func unchangedSinceBackup(bk backup.Store, w *store.Workload) bool {
	list, err := bk.List(w.ID)
	if err != nil || len(list) == 0 || w.DataDir == "" {
		return false
	}
	since := list[0].CreatedAt // newest first
	skip := map[string]bool{}
	for _, e := range deltaBackupExclude {
		skip[e] = true
	}
	changed := false
	err = filepath.WalkDir(w.DataDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && p != w.DataDir && skip[d.Name()] {
			return filepath.SkipDir
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(since) {
			changed = true
			return fs.SkipAll
		}
		return nil
	})
	return err == nil && !changed
}

// pruneDeletedBackups trims a deleted workload's backups, which nothing pruned
// before: retention only ran when a new backup was made, so a deleted
// workload's backups stayed forever. A backed-up type keeps its newest
// BackupRetainDeleted as an archive; any other type keeps none.
func (m *Manager) pruneDeletedBackups(w *store.Workload) {
	bk := m.backupStore()
	if bk == nil {
		return
	}
	keep := m.cfg.BackupRetainDeleted
	if !m.backsUp(w.Type) {
		keep = 0
	} else if keep < 0 {
		return
	}
	if err := bk.Retain(w.ID, keep); err != nil {
		log.Printf("prune backups of deleted workload %s: %v", w.ID, err)
	}
}

// DeleteBackup removes a single backup.
func (m *Manager) DeleteBackup(id string) error {
	bk := m.backupStore()
	if bk == nil {
		return ErrBackupsDisabled
	}
	return bk.Delete(id)
}

// keyFor builds the route key for a workload: <ref> for the primary, else
// <ref>-<name>. Used for both subdomain and subroute addressing.
func (m *Manager) keyFor(ref, name string) string {
	if name == "" {
		return ref
	}
	return ref + "-" + name
}

// allocHostPort assigns the next free stable port for port-per-workload
// addressing, counting up from cfg.PortBase and skipping ports already reserved
// by other workloads or currently in use. Returns 0 when port addressing is off
// (the gateway/subdomain model).
func (m *Manager) allocHostPort() int {
	if m.cfg.PortBase <= 0 {
		return 0
	}
	m.portMu.Lock()
	defer m.portMu.Unlock()
	used := map[int]bool{}
	for _, w := range m.store.ListWorkloads("") {
		if w.HostPort > 0 {
			used[w.HostPort] = true
		}
	}
	for p := m.cfg.PortBase; p < m.cfg.PortBase+2000; p++ {
		if !used[p] && portFree(p) {
			return p
		}
	}
	log.Printf("port-alloc: no free port in [%d, %d)", m.cfg.PortBase, m.cfg.PortBase+2000)
	return 0
}

// portFree reports whether a TCP port on localhost can be bound right now.
func portFree(p int) bool {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

func (m *Manager) specFor(w *store.Workload) runtime.Spec {
	// Place the workload on its region's Docker host (a worker node); empty = local.
	dockerHost := ""
	var projEnv map[string]string
	if p, err := m.store.GetProject(w.ProjectID); err == nil {
		projEnv = p.Env
		if rg, err := m.store.GetRegion(p.Region); err == nil {
			dockerHost = rg.DockerHost
		}
	}
	// Precedence: platform env, then project env, then per-workload env (most specific wins).
	env := make(map[string]string, len(m.cfg.WorkloadEnv)+len(m.cfg.TinbaseEnv)+2)
	for k, v := range m.cfg.WorkloadEnv {
		env[k] = v
	}
	if w.Type == runtime.WorkloadTinbaseProject {
		// Where tinbase itself answers. Emailed links are built on it, and it
		// has to be reachable from a mail client - left to itself tinbase uses
		// its bind address, which inside the container is 0.0.0.0:<port> and
		// means nothing to anyone. Platform tinbase env and project/workload
		// env still win.
		if ep := m.PublicEndpoint(w); ep != "" {
			env["TINBASE_API_EXTERNAL_URL"] = ep
			// Fallback for tinbase < 0.17, which has no api_external_url and
			// builds links on site_url. Overwritten just below when this
			// project has an app to point at.
			env["TINBASE_SITE_URL"] = ep
		}
		// Where the *app* lives: the default redirect when a link carries no
		// redirect_to, or one the allowlist refuses. Distinct from the above,
		// and it is the whole reason the two exist separately - pointed at the
		// database, every fallback lands a user on the API's own root, which
		// answers with a JSON health body rather than anything they can use.
		if app := m.projectAppEndpoint(w.ProjectID); app != "" {
			env["TINBASE_SITE_URL"] = app
		}
		if allow := m.projectRedirectOrigins(w.ProjectID); allow != "" {
			env["TINBASE_URI_ALLOW_LIST"] = allow
		}
		// Point tinbase's SMTP transport at the platform's mail relay, with
		// this project's own service key as the password.
		//
		// Derived here rather than pushed in with the rest of a project's env
		// because the database workload is deliberately excluded from those
		// pushes: rebooting a tenant's database because their app's
		// configuration changed is the worst failure mode available. The key is
		// already in the project's env for the app workloads, so reading it
		// here costs nothing and reboots nothing.
		//
		// The host and port come from the platform env (ORCHD_TINBASE_ENV),
		// which is applied after this, so a deployment can still override any
		// of it.
		if key := projEnv["RAPIDNATIVE_GLOBAL_SERVICES_KEY"]; key != "" && m.cfg.TinbaseSMTPHost != "" {
			env["TINBASE_SMTP_HOST"] = m.cfg.TinbaseSMTPHost
			env["TINBASE_SMTP_PORT"] = strconv.Itoa(m.cfg.TinbaseSMTPPort)
			env["TINBASE_SMTP_USER"] = "project"
			env["TINBASE_SMTP_PASS"] = key
			if m.cfg.TinbaseSMTPAdminEmail != "" {
				env["TINBASE_SMTP_ADMIN_EMAIL"] = m.cfg.TinbaseSMTPAdminEmail
			}
			if m.cfg.TinbaseSMTPSenderName != "" {
				env["TINBASE_SMTP_SENDER_NAME"] = m.cfg.TinbaseSMTPSenderName
			}
		}
		// Point tinbase's Twilio provider at the platform's SMS gateway the
		// same way: the project id is the "account sid", its service key the
		// "auth token". tinbase fills whatever a project's [auth.sms.twilio]
		// block leaves empty from these, so a project that turns phone auth
		// on in config.toml sends through the gateway with nothing else to
		// configure, and one with its own Twilio account overrides all three.
		if key := projEnv["RAPIDNATIVE_GLOBAL_SERVICES_KEY"]; key != "" && m.cfg.TinbaseSMSAPIURL != "" {
			env["TINBASE_SMS_TWILIO_ACCOUNT_SID"] = w.ProjectID
			env["TINBASE_SMS_TWILIO_AUTH_TOKEN"] = key
			env["TINBASE_SMS_TWILIO_API_URL"] = m.cfg.TinbaseSMSAPIURL
		}
		for k, v := range m.cfg.TinbaseEnv {
			env[k] = v
		}
	}
	env["TINBASE_JWT_SECRET"] = w.JWTSecret
	for k, v := range projEnv {
		env[k] = v
	}
	for k, v := range w.Env {
		env[k] = v
	}
	// Resolve ${route.<name>} / ${workload.<name>.*} / ${project.ref} tokens
	// against sibling workloads (see interpolate.go). Runs on every boot so
	// values track route and key changes — and heals a sibling whose keys never
	// got minted first, since resolving them to "" boots an app that cannot
	// talk to its own database.
	m.repairProjectKeys(w.ProjectID)
	env = m.interpolateEnv(w, env)
	// Expo inlines only EXPO_PUBLIC_-prefixed variables into the client bundle,
	// so EXPO_DEV_SERVER_ORIGIN - which the templates set to ${route.mobile} -
	// is present in the container and `undefined` in the app. Code that reads it
	// to build an absolute URL silently gets "", and a password-reset link then
	// goes out with no redirect_to at all, landing the user on the database's
	// own origin.
	//
	// Mirrored under the public name rather than renamed: the unprefixed one is
	// Expo's own (expo-modules-core declares it), and a template or a project
	// may already read it server-side. Set after interpolation, since before it
	// the value is still the literal token.
	if origin := env["EXPO_DEV_SERVER_ORIGIN"]; origin != "" {
		if _, ok := env["EXPO_PUBLIC_DEV_SERVER_ORIGIN"]; !ok {
			env["EXPO_PUBLIC_DEV_SERVER_ORIGIN"] = origin
		}
	}
	// Boot-from-image: the docker driver runs the frozen, versioned image tag
	// built for this workspace. The local/process driver ignores Image and boots
	// from the tarball-materialized DataDir instead.
	image := w.Image
	if w.ImageVer != "" && w.Workspace != "" {
		if im, err := m.store.GetImage(w.Template, w.ImageVer); err == nil {
			if tag, ok := im.Dockers[w.Workspace]; ok {
				image = tag
			}
		}
	}
	wsDir, appMount, depsPath, depsHost := m.workspaceMount(w)
	// Dev servers may install dependencies AND rebundle on first boot, and a
	// caller's manifest can pull in a very large tree (one project's install is
	// ~420k files). 300s was not enough: the boot missed the window, the
	// runtime reported failure, and the workload was torn down and retried in a
	// loop — each retry redoing the same install from scratch. First boots are
	// slow but they are not stuck, so wait properly. Provisioning already runs
	// in the background, so nothing user-facing blocks on this.
	var ready time.Duration
	if w.Type == runtime.WorkloadRapidNativeDev {
		ready = 15 * time.Minute
		if m.workloadIsPreset(w) {
			// A preset image has no boot install and answers its manifest
			// immediately; 120s is gVisor start plus generous headroom. Keeping
			// 15m here would let one genuinely broken container pin a wake (and
			// its caller) for a quarter of an hour.
			ready = 120 * time.Second
		}
	}
	// A database booting with a dump to load (a restore, or a restore whose
	// earlier boot was cut short: tinbase keeps the archive until it loads)
	// unpacks the archive, loads the SQL and copies every stored file before it
	// serves. The 90s default is sized for a plain boot: on 2026-12-11 a 227 MB
	// dump (40s on an idle box) missed it on a busy one, the restore was
	// reported failed, and the caller put an empty database in its place.
	if d := restoreReadyTimeout(w); d > 0 {
		ready = d
	}
	mem := w.MemoryMB
	if floor := m.cfg.ImageMinMemoryMB[image]; mem > 0 && mem < floor {
		mem = floor
	}
	return runtime.Spec{
		Type:           w.Type,
		Ref:            w.ID, // runtime key = workload id
		DataDir:        w.DataDir,
		Image:          image,
		Template:       w.Template,
		Port:           w.Port,
		HostPort:       w.HostPort,
		TemplateSrc:    m.templatePath(w.Template),
		Workspace:      w.Workspace,
		WorkspaceDir:   wsDir,
		AppMount:       appMount,
		DepsPath:       depsPath,
		DepsHostDir:    depsHost,
		HostAliases:    m.cfg.HostAliases,
		ReadOnlyMounts: m.cfg.ReadOnlyMounts,
		ReadyTimeout:   ready,
		DockerHost:     dockerHost,
		Env:            env,
		Limits: runtime.Limits{
			MemoryMB:  mem,
			CPUs:      w.CPUs,
			PidsLimit: m.cfg.PidsLimit,
		},
	}
}

// workspaceMount computes the volume-run mounts for a template/image workload
// under the docker driver: the seeded workspace source (DataDir/<dir>) mounts
// over the image's app directory, so what runs is the per-project tree —
// deltas and live file sync included — not the code baked at image build. For
// node workspaces the image's installed node_modules is preserved via a named
// deps volume (docker initializes it from the image on first use). Returns
// zero values (no mounts, run the baked image) for tinbase workloads, plain
// preset images, and docker-only imported images with no seeded tree.
func (m *Manager) workspaceMount(w *store.Workload) (wsDir, appMount, depsPath, depsHostDir string) {
	if w.Type != runtime.WorkloadRapidNativeDev || w.Template == "" || w.Workspace == "" {
		return "", "", "", ""
	}
	if _, err := os.Stat(filepath.Join(w.DataDir, ".orchd-seeded")); err != nil {
		return "", "", "", "" // no materialized tree (docker-only imported image)
	}

	kind, dir, preset := "", w.Workspace, false // legacy fallback: dir == workspace name
	if w.ImageVer != "" {
		if im, err := m.store.GetImage(w.Template, w.ImageVer); err == nil {
			for _, iw := range im.Workloads {
				if iw.Workspace == w.Workspace {
					kind, preset = iw.Kind, iw.Preset
					if iw.Dir != "" || iw.Kind == "tinbase" {
						dir = iw.Dir
					}
					break
				}
			}
		}
	}
	if kind == "" {
		if base := m.templatePath(w.Template); base != "" {
			if man, err := template.Load(base); err == nil {
				if tw, ok := man.Find(w.Workspace); ok {
					kind, dir, preset = tw.Kind, tw.Dir, tw.UsesPresetImage()
				}
			}
		}
	}

	switch kind {
	case "node":
		if preset {
			// Preset image: mount the seeded tree at /app and NOTHING over
			// node_modules. The default node arm would hand the driver an empty
			// deps path and the driver would mount an empty named volume there,
			// shadowing both the image's global tools and any node_modules the
			// project itself carries (reanimated resolves its plugin from it).
			return dir, "/app", "", ""
		}
		// Prefer the shared read-only deps extraction (one per image version);
		// absent that, the driver falls back to a per-workload named volume.
		if w.ImageVer != "" {
			if d := m.imageDepsDir(w.Template, w.ImageVer, w.Workspace); dirExists(d) {
				return dir, "/app", "/app/node_modules", d
			}
		}
		return dir, "/app", "/app/node_modules", ""
	case "static":
		return dir, "/usr/share/nginx/html", "", ""
	}
	return "", "", "", ""
}

// workloadIsPreset reports whether a workload's workspace runs a preset image
// (see template.Workload.UsesPresetImage), resolved the same way
// workspaceMount resolves kind: frozen image record first, template fallback.
func (m *Manager) workloadIsPreset(w *store.Workload) bool {
	if w.Type != runtime.WorkloadRapidNativeDev || w.Template == "" || w.Workspace == "" {
		return false
	}
	if w.ImageVer != "" {
		if im, err := m.store.GetImage(w.Template, w.ImageVer); err == nil {
			for _, iw := range im.Workloads {
				if iw.Workspace == w.Workspace {
					return iw.Preset
				}
			}
		}
	}
	if base := m.templatePath(w.Template); base != "" {
		if man, err := template.Load(base); err == nil {
			if tw, ok := man.Find(w.Workspace); ok {
				return tw.UsesPresetImage()
			}
		}
	}
	return false
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// defaultLimits returns the config default memory/CPU caps for a workload type.
func (m *Manager) defaultLimits(t runtime.WorkloadType) (memMB int, cpus float64) {
	if t == runtime.WorkloadRapidNativeDev {
		return m.cfg.DevMemMB, m.cfg.DevCPUs
	}
	return m.cfg.TinbaseMemMB, m.cfg.TinbaseCPUs
}

// reclaimPath removes an on-disk data path (a workload volume or a project dir)
// after its containers are gone. It refuses to delete anything outside the
// configured data root, as a guard against a bad path wiping the wrong thing.
func (m *Manager) reclaimPath(dir string) {
	if dir == "" {
		return
	}
	root := filepath.Clean(m.cfg.DataRoot)
	d := filepath.Clean(dir)
	if root == "" || d == root || !strings.HasPrefix(d, root+string(os.PathSeparator)) {
		log.Printf("reclaim: refusing to remove %q (outside data root %q)", d, root)
		return
	}
	if err := os.RemoveAll(d); err != nil {
		log.Printf("reclaim: %s: %v", d, err)
	}
}

func (m *Manager) markLive(id, addr string) {
	m.mu.Lock()
	now := time.Now()
	m.live[id] = &liveInstance{addr: addr, lastSeen: now, startedAt: now}
	delete(m.unowned, id)
	m.mu.Unlock()
}

func (m *Manager) forget(id string) {
	m.mu.Lock()
	delete(m.live, id)
	m.mu.Unlock()
}

func (m *Manager) touch(id string) {
	m.mu.Lock()
	if li, ok := m.live[id]; ok {
		li.lastSeen = time.Now()
	}
	m.mu.Unlock()
}

func (m *Manager) refLock(id string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.refLocks[id]
	if !ok {
		l = &sync.Mutex{}
		m.refLocks[id] = l
	}
	return l
}

// mintKeys derives a tinbase project's anon and service_role tokens from its
// JWT secret. It used to ask tinbase in a container, which hung or failed under
// load: workloads were stored with empty keys (35 of 226 on 2026-08-14) and
// re-created projects took 3+ minutes (2026-11-17). keys.go signs them directly.
// EnsureKeys mints and persists a tinbase workload's tokens if they are
// missing, so a workload that was created during a minting failure heals
// instead of serving an app that cannot authenticate. Returns true when it
// repaired something.
func (m *Manager) EnsureKeys(w *store.Workload) bool {
	if w == nil || w.Type != runtime.WorkloadTinbaseProject || w.JWTSecret == "" {
		return false
	}
	if w.AnonKey != "" && w.SvcKey != "" {
		return false
	}
	if last, ok := m.keyRepairTried.Load(w.ID); ok {
		if t, _ := last.(time.Time); time.Since(t) < 10*time.Minute {
			return false // already tried recently; don't stall every boot
		}
	}
	m.keyRepairTried.Store(w.ID, time.Now())
	// ONE attempt here: this runs on the boot path, where a working mint takes
	// a second or two and a broken one must not add backoff to every wake. The
	// retrying variant belongs at creation, where provisioning is already
	// asynchronous.
	anon, svc := m.mintKeysOnce(w.JWTSecret)
	if anon == "" || svc == "" {
		log.Printf("EnsureKeys %s: still cannot mint keys", w.ID)
		return false
	}
	w.AnonKey, w.SvcKey = anon, svc
	if err := m.store.PutWorkload(w); err != nil {
		log.Printf("EnsureKeys %s: persist failed: %v", w.ID, err)
		return false
	}
	log.Printf("EnsureKeys %s: minted missing keys", w.ID)
	return true
}

// repairProjectKeys heals every tinbase workload of a project before its
// siblings' env is resolved from them.
func (m *Manager) repairProjectKeys(projectID string) {
	for _, w := range m.store.ListWorkloads(projectID) {
		_ = m.EnsureKeys(w)
	}
}

func (m *Manager) mintKeys(secret string) (anon, svc string) {
	return m.mintKeysOnce(secret)
}

// mintKeysOnce signs the keys in-process (keys.go); it can no longer fail or hang.
func (m *Manager) mintKeysOnce(secret string) (anon, svc string) {
	if secret == "" {
		return "", ""
	}
	return signTinbaseKeys(secret)
}

func newRef() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	if b[0] >= '0' && b[0] <= '9' {
		b[0] = 'a' // valid DNS label: start with a letter
	}
	return string(b), nil
}

func newSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// fetchRestoreBackup downloads opts' RestoreBackup once and hands it to the
// project's database spec (the first tinbase one). The returned func removes
// the download if registration never moved it into place.
func (m *Manager) fetchRestoreBackup(specs []WorkloadSpec, opts []CreateOptions) (func(), error) {
	id := ""
	for _, o := range opts {
		if o.RestoreBackup != "" {
			id = o.RestoreBackup
		}
	}
	if id == "" {
		return func() {}, nil
	}
	if backup.KindOf(id) != backup.KindDump {
		return nil, fmt.Errorf("%w: %s is not a dump backup", ErrBadRestoreBackup, id)
	}
	bk := m.backupStore()
	if bk == nil {
		return nil, fmt.Errorf("%w: backups are not configured", ErrBadRestoreBackup)
	}
	target := -1
	for i := range specs {
		t := specs[i].Type
		if p, ok := Catalog[specs[i].Preset]; ok && t == "" {
			t = p.Type
		}
		if t == "" || t == runtime.WorkloadTinbaseProject {
			target = i
			break
		}
	}
	if target < 0 {
		return nil, fmt.Errorf("%w: the project has no database to start from %s", ErrBadRestoreBackup, id)
	}
	// Under the data root, so the move into the data dir is a rename.
	dir := filepath.Join(m.cfg.DataRoot, "restore-at-create")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRestoreBackup, err)
	}
	ref, err := newRef()
	if err != nil {
		return nil, err
	}
	file := filepath.Join(dir, ref+".tar.gz")
	if err := bk.Fetch(id, file); err != nil {
		_ = os.Remove(file)
		return nil, fmt.Errorf("%w: fetching %s: %v", ErrBadRestoreBackup, id, err)
	}
	if fi, err := os.Stat(file); err != nil || fi.Size() == 0 {
		_ = os.Remove(file)
		return nil, fmt.Errorf("%w: %s is empty", ErrBadRestoreBackup, id)
	}
	specs[target].RestoreFile, specs[target].RestoreBackup = file, id
	return func() { _ = os.Remove(file) }, nil
}
