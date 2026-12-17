// Package pluginlease issues and reclaims disposable instances for plugins.
//
// A lease is fleet's answer to "run this job in a throwaway container": the
// plugin asks for an instance, fleet enforces the manifest budget, records
// ownership, and reaps the instance when its TTL expires. The plugin never
// holds an Incus credential, and the worker never holds the plugin token.
package pluginlease

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lxc/incus/v7/shared/units"

	"github.com/mickeyzzc/incus-fleet/internal/instances"
	"github.com/mickeyzzc/incus-fleet/internal/plugin"
	"github.com/mickeyzzc/incus-fleet/internal/store"
)

// provisionTimeout bounds one instance create/start after admission. It is
// deliberately longer than any HTTP client timeout: the lease row exists, so
// the work must reach a terminal state even if the caller disconnected.
const provisionTimeout = 10 * time.Minute

// Errors returned by the lease service. The HTTP layer maps each to a status
// code so a plugin can tell "retry later" apart from "you are not allowed".
var (
	// ErrDisabled means plugins.leases.enabled is off.
	ErrDisabled = errors.New("pluginlease: instance leases are disabled")
	// ErrCapabilityNotDeclared means the manifest has no leases block.
	ErrCapabilityNotDeclared = errors.New("pluginlease: plugin does not declare the leases capability")
	// ErrNotInstalled means no installed-plugin row supplies a cluster.
	ErrNotInstalled = errors.New("pluginlease: plugin is not installed")
	// ErrInvalidRequest marks a lease request that failed validation.
	ErrInvalidRequest = errors.New("pluginlease: invalid request")
	// ErrNetworkUnconfigured means plugins.leases.network is empty.
	ErrNetworkUnconfigured = errors.New("pluginlease: plugins.leases.network is not configured")
)

// Config is the fleet-side policy applied to every lease.
type Config struct {
	Enabled      bool
	Network      string
	StoragePool  string
	MaxTTL       time.Duration
	ReapInterval time.Duration
	Logger       *slog.Logger
	// Clock is injectable so tests never sleep.
	Clock func() time.Time
	// Events publishes lease lifecycle events. Nil is allowed.
	Events func(ctx context.Context, typ, subject string)
}

// Store is the persistence half of the service.
type Store interface {
	CreatePluginLeaseWithQuota(ctx context.Context, lease *store.PluginLease, limits store.LeaseLimits) error
	GetPluginLease(ctx context.Context, id string) (*store.PluginLease, error)
	GetPluginLeaseByIdempotencyKey(ctx context.Context, pluginID, key string) (*store.PluginLease, error)
	ListPluginLeases(ctx context.Context, pluginID string, includeReleased bool, limit int) ([]*store.PluginLease, error)
	ListAllPluginLeases(ctx context.Context, includeReleased bool, limit int) ([]*store.PluginLease, error)
	ListExpiredPluginLeases(ctx context.Context, now time.Time, limit int) ([]*store.PluginLease, error)
	UpdatePluginLeaseState(ctx context.Context, id, state, detail string, releasedAt time.Time) error
	RequeuePluginLease(ctx context.Context, id string, expiresAt, now time.Time) error
	LeaseUsage(ctx context.Context, pluginID string) (int, int, int, error)
	GetInstalledPlugin(ctx context.Context, id string) (*store.InstalledPlugin, error)
	RecordHostAudit(ctx context.Context, entry *store.HostAudit) error
}

// ManifestSource resolves a plugin id to its manifest. The registry is the
// production implementation.
type ManifestSource interface {
	Get(id string) (plugin.Plugin, bool)
}

// InstanceOps is the slice of the instance service leases need.
type InstanceOps interface {
	Create(ctx context.Context, cluster string, req instances.CreateRequest) (instances.Detail, error)
	CloneInstance(ctx context.Context, cluster, source string, req instances.CloneRequest) (instances.Detail, error)
	Delete(ctx context.Context, cluster, name string, force, deleteVolumes bool) error
	ResolveImageFingerprint(cluster string, image string) (string, error)
	Get(cluster, name string) (instances.Detail, error)
}

// Request is one lease application. Sizes and TTL may only lower the manifest
// ceiling; fleet clamps rather than trusting the caller.
type Request struct {
	Image          string            `json:"image"`
	CPU            int               `json:"cpu,omitempty"`
	MemoryMB       int               `json:"memory_mb,omitempty"`
	RootDiskSize   string            `json:"root_disk_size,omitempty"`
	TTLSeconds     int               `json:"ttl_seconds,omitempty"`
	Purpose        string            `json:"purpose,omitempty"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
	CloneFrom      string            `json:"clone_from,omitempty"`
	Annotations    map[string]string `json:"annotations,omitempty"`
}

// Usage is the budget picture shown in the plugin detail view.
type Usage struct {
	Enabled       bool `json:"enabled"`
	Active        int  `json:"active"`
	MaxConcurrent int  `json:"max_concurrent,omitempty"`
	CPU           int  `json:"cpu"`
	MaxCPU        int  `json:"max_cpu,omitempty"`
	MemoryMB      int  `json:"memory_mb"`
	MaxMemoryMB   int  `json:"max_memory_mb,omitempty"`
}

// Service issues leases, releases them and reaps expired ones.
type Service struct {
	store     Store
	manifests ManifestSource
	ops       InstanceOps
	cfg       Config
	metrics   *metrics
}

// New builds a lease service. Defaults keep a misconfigured caller safe: a
// one-hour ceiling and a silently defaulted pool.
func New(st Store, manifests ManifestSource, ops InstanceOps, cfg Config) *Service {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.MaxTTL <= 0 {
		cfg.MaxTTL = time.Hour
	}
	if strings.TrimSpace(cfg.StoragePool) == "" {
		cfg.StoragePool = "default"
	}
	if cfg.ReapInterval <= 0 {
		cfg.ReapInterval = 30 * time.Second
	}

	return &Service{store: st, manifests: manifests, ops: ops, cfg: cfg, metrics: newMetrics()}
}

// Enabled reports whether leases are switched on.
func (s *Service) Enabled() bool { return s.cfg.Enabled }

// Create admits, records and provisions one lease. A repeated idempotency key
// returns the original lease instead of minting a second worker.
func (s *Service) Create(ctx context.Context, pluginID string, req Request) (lease *store.PluginLease, err error) {
	pluginID = strings.TrimSpace(pluginID)
	started := s.cfg.Clock()
	defer func() {
		result, reason := ResultOK, ""
		if err != nil {
			result, reason = ResultRejected, admissionReason(err)
		}
		s.metrics.observeAdmission(pluginID, result, reason, s.cfg.Clock().Sub(started).Seconds())
	}()
	if !s.cfg.Enabled {
		return nil, ErrDisabled
	}
	if pluginID == "" {
		return nil, fmt.Errorf("%w: plugin id is required", ErrInvalidRequest)
	}
	capability, installed, err := s.capability(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if err := req.validate(capability, s.cfg.MaxTTL); err != nil {
		return nil, err
	}
	if strings.TrimSpace(s.cfg.Network) == "" {
		return nil, ErrNetworkUnconfigured
	}

	if req.IdempotencyKey != "" {
		existing, err := s.store.GetPluginLeaseByIdempotencyKey(ctx, pluginID, req.IdempotencyKey)
		if err == nil {
			if existing.State == store.PluginLeaseProvisioning || existing.State == store.PluginLeaseRunning {
				return existing, nil
			}
			// A finished attempt (failed, released or expired) left no worker
			// behind. Requeue the row so a retried job gets a fresh worker
			// instead of being blocked forever on its idempotency key.
			return s.requeue(ctx, existing, capability, req)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}

	now := s.cfg.Clock().UTC()
	ttl := req.effectiveTTL(capability, s.cfg.MaxTTL)
	id := store.NewID()
	lease = &store.PluginLease{
		ID:             id,
		PluginID:       pluginID,
		Purpose:        strings.TrimSpace(req.Purpose),
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey),
		Cluster:        installed.Cluster,
		Instance:       leaseName(capability.NamePrefix, pluginID, id),
		Image:          strings.TrimSpace(req.Image),
		CPU:            req.effectiveCPU(capability),
		MemoryMB:       req.effectiveMemoryMB(capability),
		TTLSeconds:     int(ttl.Seconds()),
		State:          store.PluginLeaseProvisioning,
		Annotations:    req.Annotations,
		CreatedAt:      now,
		ExpiresAt:      now.Add(ttl),
	}

	limits := store.LeaseLimits{
		MaxConcurrent: capability.MaxConcurrent,
		MaxCPU:        capability.MaxCPU,
		MaxMemoryMB:   capability.MaxMemoryMB,
	}
	if err := s.store.CreatePluginLeaseWithQuota(ctx, lease, limits); err != nil {
		return nil, err
	}

	// Provisioning creates and starts an instance, which for a large worker
	// image can outlive the caller's HTTP timeout. Detach from the request
	// cancellation so a client giving up leaves a consistent lease: running
	// on success, failed on error, never stuck in provisioning.
	provisionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), provisionTimeout)
	defer cancel()
	if err := s.provision(provisionCtx, lease, req); err != nil {
		_ = s.store.UpdatePluginLeaseState(provisionCtx, lease.ID, store.PluginLeaseFailed, err.Error(), now)
		lease.State = store.PluginLeaseFailed
		s.audit(ctx, lease, "plugin.lease.create", "error", err.Error())
		return nil, err
	}

	if err := s.store.UpdatePluginLeaseState(provisionCtx, lease.ID, store.PluginLeaseRunning, "", time.Time{}); err != nil {
		return nil, err
	}
	lease.State = store.PluginLeaseRunning
	s.audit(ctx, lease, "plugin.lease.create", "ok",
		fmt.Sprintf("image=%s cpu=%d memory_mb=%d ttl=%s", lease.Image, lease.CPU, lease.MemoryMB, ttl))
	s.publish(ctx, plugin.EventLeaseCreated, lease.ID)

	return lease, nil
}

// requeue re-provisions a finished lease in place under a fresh TTL.
func (s *Service) requeue(ctx context.Context, lease *store.PluginLease, capability plugin.LeasesCapability, req Request) (*store.PluginLease, error) {
	now := s.cfg.Clock().UTC()
	ttl := req.effectiveTTL(capability, s.cfg.MaxTTL)
	if err := s.store.RequeuePluginLease(ctx, lease.ID, now.Add(ttl), now); err != nil {
		return nil, err
	}
	lease.State = store.PluginLeaseProvisioning
	lease.CreatedAt = now
	lease.ExpiresAt = now.Add(ttl)
	lease.ReleasedAt = time.Time{}
	provisionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), provisionTimeout)
	defer cancel()
	if err := s.provision(provisionCtx, lease, req); err != nil {
		_ = s.store.UpdatePluginLeaseState(provisionCtx, lease.ID, store.PluginLeaseFailed, err.Error(), now)
		lease.State = store.PluginLeaseFailed
		s.audit(ctx, lease, "plugin.lease.create", "error", err.Error())

		return nil, err
	}
	if err := s.store.UpdatePluginLeaseState(provisionCtx, lease.ID, store.PluginLeaseRunning, "", time.Time{}); err != nil {
		return nil, err
	}
	lease.State = store.PluginLeaseRunning
	s.audit(ctx, lease, "plugin.lease.create", "ok", "requeued after previous attempt finished")
	s.publish(ctx, plugin.EventLeaseCreated, lease.ID)

	return lease, nil
}

// List returns one plugin's leases. An empty plugin id lists every plugin and
// is reserved for operators.
func (s *Service) List(ctx context.Context, pluginID string, includeReleased bool) ([]*store.PluginLease, error) {
	if pluginID == "" {
		return s.store.ListAllPluginLeases(ctx, includeReleased, 200)
	}

	return s.store.ListPluginLeases(ctx, pluginID, includeReleased, 200)
}

// Get loads one lease and hides another plugin's lease behind ErrNotFound.
func (s *Service) Get(ctx context.Context, pluginID, id string) (*store.PluginLease, error) {
	lease, err := s.store.GetPluginLease(ctx, id)
	if err != nil {
		return nil, err
	}
	if pluginID != "" && lease.PluginID != pluginID {
		return nil, store.ErrNotFound
	}

	return lease, nil
}

// Release stops and deletes a lease's instance, then marks it released.
// Releasing an already finished lease is a no-op so a retrying caller does not
// get an error.
func (s *Service) Release(ctx context.Context, pluginID, id string, force bool) error {
	lease, err := s.Get(ctx, pluginID, id)
	if err != nil {
		return err
	}
	switch lease.State {
	case store.PluginLeaseReleased, store.PluginLeaseExpired, store.PluginLeaseFailed:
		return nil
	}

	if err := s.ops.Delete(ctx, lease.Cluster, lease.Instance, force, true); err != nil &&
		!errors.Is(err, instances.ErrNotFound) {
		s.cfg.Logger.Warn("plugin lease release failed",
			"plugin", lease.PluginID, "lease", lease.ID, "error", err)
		return err
	}

	now := s.cfg.Clock().UTC()
	if err := s.store.UpdatePluginLeaseState(ctx, lease.ID, store.PluginLeaseReleased, "", now); err != nil {
		return err
	}
	lease.State = store.PluginLeaseReleased
	lease.ReleasedAt = now
	s.audit(ctx, lease, "plugin.lease.release", "ok", "released by request")
	s.publish(ctx, plugin.EventLeaseReleased, lease.ID)

	return nil
}

// Reap deletes instances whose lease expired. It is the backstop for a plugin
// that crashed before releasing; the instance is ephemeral, so a stop is
// usually enough, but a hard delete is what removes it deterministically.
func (s *Service) Reap(ctx context.Context) (int, error) {
	if !s.cfg.Enabled {
		return 0, nil
	}
	now := s.cfg.Clock().UTC()
	leases, err := s.store.ListExpiredPluginLeases(ctx, now, 100)
	if err != nil {
		return 0, err
	}

	reaped := 0
	for _, lease := range leases {
		if err := s.ops.Delete(ctx, lease.Cluster, lease.Instance, true, true); err != nil &&
			!errors.Is(err, instances.ErrNotFound) {
			// Keep the row active: the next pass retries, and the plugin's
			// usage stays honest until the instance is really gone.
			_ = s.store.UpdatePluginLeaseState(ctx, lease.ID, lease.State,
				"reap failed: "+err.Error(), time.Time{})
			delay := now.Sub(lease.ExpiresAt).Seconds()
			if delay < 0 {
				delay = 0
			}
			s.metrics.observeReap(lease.PluginID, "error", delay)
			s.cfg.Logger.Warn("plugin lease reap failed",
				"plugin", lease.PluginID, "lease", lease.ID, "error", err)
			continue
		}
		if err := s.store.UpdatePluginLeaseState(ctx, lease.ID, store.PluginLeaseExpired, "ttl expired", now); err != nil {
			return reaped, err
		}
		lease.State = store.PluginLeaseExpired
		lease.ReleasedAt = now
		delay := now.Sub(lease.ExpiresAt).Seconds()
		if delay < 0 {
			delay = 0
		}
		s.metrics.observeReap(lease.PluginID, ResultOK, delay)
		s.audit(ctx, lease, "plugin.lease.expire", "ok", "ttl expired")
		s.publish(ctx, plugin.EventLeaseExpired, lease.ID)
		reaped++
	}

	return reaped, nil
}

// RunReaper sweeps expired leases until the context is cancelled.
func (s *Service) RunReaper(ctx context.Context) {
	if !s.cfg.Enabled {
		return
	}
	ticker := time.NewTicker(s.cfg.ReapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.Reap(ctx); err != nil {
				s.cfg.Logger.Warn("plugin lease reaper failed", "error", err)
			}
		}
	}
}

// MetricsSnapshot returns a copy of the admission and reaper counters that
// fleet exports through the telemetry ring buffer.
func (s *Service) MetricsSnapshot() MetricsSnapshot {
	return s.metrics.snapshot()
}

// Usage reports the budget a plugin consumes and the manifest ceiling.
func (s *Service) Usage(ctx context.Context, pluginID string) (Usage, error) {
	active, cpu, memory, err := s.store.LeaseUsage(ctx, pluginID)
	if err != nil {
		return Usage{}, err
	}
	out := Usage{Enabled: s.cfg.Enabled, Active: active, CPU: cpu, MemoryMB: memory}
	if p, ok := s.manifests.Get(pluginID); ok {
		capability := p.Manifest().Capabilities.Leases
		out.MaxConcurrent = capability.MaxConcurrent
		out.MaxCPU = capability.MaxCPU
		out.MaxMemoryMB = capability.MaxMemoryMB
	}

	return out, nil
}

func (s *Service) capability(ctx context.Context, pluginID string) (plugin.LeasesCapability, *store.InstalledPlugin, error) {
	p, ok := s.manifests.Get(pluginID)
	if !ok {
		return plugin.LeasesCapability{}, nil, ErrCapabilityNotDeclared
	}
	capability := p.Manifest().Capabilities.Leases
	if !capability.Declared() {
		return plugin.LeasesCapability{}, nil, ErrCapabilityNotDeclared
	}
	installed, err := s.store.GetInstalledPlugin(ctx, pluginID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return plugin.LeasesCapability{}, nil, ErrNotInstalled
		}
		return plugin.LeasesCapability{}, nil, err
	}
	if strings.TrimSpace(installed.Cluster) == "" {
		return plugin.LeasesCapability{}, nil, ErrNotInstalled
	}

	return capability, installed, nil
}

func (s *Service) provision(ctx context.Context, lease *store.PluginLease, req Request) error {
	if req.CloneFrom != "" {
		start := true
		_, err := s.ops.CloneInstance(ctx, lease.Cluster, strings.TrimSpace(req.CloneFrom),
			instances.CloneRequest{Target: lease.Instance, Start: &start, Ephemeral: true})
		if err != nil {
			return fmt.Errorf("pluginlease: clone %s: %w", req.CloneFrom, err)
		}

		return nil
	}

	fingerprint, err := s.ops.ResolveImageFingerprint(lease.Cluster, lease.Image)
	if err != nil {
		return fmt.Errorf("pluginlease: resolve image %s: %w", lease.Image, err)
	}
	// Co-locate the worker with the plugin instance. A cluster bridge network
	// is per member, so a worker scheduled elsewhere cannot reach the manager
	// that is supposed to hand it a claim.
	member, err := s.pluginMember(ctx, lease)
	if err != nil {
		return err
	}
	_, err = s.ops.Create(ctx, lease.Cluster, instances.CreateRequest{
		Name:         lease.Instance,
		Type:         "container",
		Member:       member,
		Image:        fingerprint,
		Description:  leaseDescription(lease),
		CPU:          strconv.Itoa(lease.CPU),
		Memory:       fmt.Sprintf("%dMiB", lease.MemoryMB),
		RootDiskSize: strings.TrimSpace(req.RootDiskSize),
		StoragePool:  s.cfg.StoragePool,
		Network:      s.cfg.Network,
		Ephemeral:    true,
		Config: map[string]string{
			"user.fleet.lease":  lease.ID,
			"user.fleet.plugin": lease.PluginID,
		},
	})
	if err != nil {
		return fmt.Errorf("pluginlease: provision %s: %w", lease.Instance, err)
	}

	return nil
}

// pluginMember resolves the cluster member that hosts the plugin instance.
// An empty result lets fleet's scheduler pick when the instance lookup is
// unavailable, so a temporarily unreachable manager does not block jobs.
func (s *Service) pluginMember(ctx context.Context, lease *store.PluginLease) (string, error) {
	installed, err := s.store.GetInstalledPlugin(ctx, lease.PluginID)
	if err != nil || strings.TrimSpace(installed.Instance) == "" {
		return "", nil
	}
	detail, err := s.ops.Get(lease.Cluster, installed.Instance)
	if err != nil {
		return "", nil
	}

	return strings.TrimSpace(detail.Location), nil
}

func (s *Service) audit(ctx context.Context, lease *store.PluginLease, action, result, detail string) {
	if err := s.store.RecordHostAudit(ctx, &store.HostAudit{
		ID:      store.NewID(),
		At:      s.cfg.Clock().UTC(),
		Actor:   "plugin:" + lease.PluginID,
		Backend: "plugin-lease",
		Cluster: lease.Cluster,
		Action:  action,
		Result:  result,
		Detail:  truncate(detail, 300),
	}); err != nil {
		s.cfg.Logger.Warn("plugin lease audit failed", "lease", lease.ID, "error", err)
	}
}

func (s *Service) publish(ctx context.Context, typ, subject string) {
	if s.cfg.Events != nil {
		s.cfg.Events(ctx, typ, subject)
	}
}

func leaseDescription(lease *store.PluginLease) string {
	purpose := strings.TrimSpace(lease.Purpose)
	if purpose == "" {
		purpose = "worker"
	}

	return fmt.Sprintf("plugin lease %s %s", lease.PluginID, purpose)
}

var (
	purposeRE       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,63}$`)
	idempotencyRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	annotationKeyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
)

const (
	// maxLeaseAnnotations bounds the escape hatch so annotations stay labels,
	// not a side channel for blobs or secrets.
	maxLeaseAnnotations   = 8
	maxAnnotationValueLen = 256
	// Absolute request bounds mirror the manifest ceiling, so a manifest with
	// no max_cpu still cannot ask for an unbounded instance.
	maxRequestCPU      = 128
	maxRequestMemoryMB = 262144
)

func (r Request) validate(capability plugin.LeasesCapability, maxTTL time.Duration) error {
	image := strings.TrimSpace(r.Image)
	if r.CloneFrom == "" && image == "" {
		return fmt.Errorf("%w: image is required unless clone_from is set", ErrInvalidRequest)
	}
	if image != "" && !containsString(capability.Images, image) {
		return fmt.Errorf("%w: image %q is not in the plugin's leases.images allowlist", ErrInvalidRequest, image)
	}
	if r.CloneFrom != "" && !containsString(capability.CloneFrom, strings.TrimSpace(r.CloneFrom)) {
		return fmt.Errorf("%w: clone_from %q is not in the plugin's leases.clone_from allowlist", ErrInvalidRequest, r.CloneFrom)
	}
	if r.CPU < 0 || r.CPU > maxRequestCPU {
		return fmt.Errorf("%w: cpu must be between 0 and %d", ErrInvalidRequest, maxRequestCPU)
	}
	if capability.MaxCPU > 0 && r.CPU > capability.MaxCPU {
		return fmt.Errorf("%w: cpu must be between 1 and %d", ErrInvalidRequest, capability.MaxCPU)
	}
	if r.MemoryMB < 0 || r.MemoryMB > maxRequestMemoryMB {
		return fmt.Errorf("%w: memory_mb must be between 0 and %d", ErrInvalidRequest, maxRequestMemoryMB)
	}
	if capability.MaxMemoryMB > 0 && r.MemoryMB > capability.MaxMemoryMB {
		return fmt.Errorf("%w: memory_mb must be between 1 and %d", ErrInvalidRequest, capability.MaxMemoryMB)
	}
	if disk := strings.TrimSpace(r.RootDiskSize); disk != "" {
		if size, err := units.ParseByteSizeString(disk); err != nil || size <= 0 {
			return fmt.Errorf("%w: root_disk_size must be a positive size such as 40GiB", ErrInvalidRequest)
		}
	}
	if r.TTLSeconds <= 0 {
		return fmt.Errorf("%w: ttl_seconds must be positive", ErrInvalidRequest)
	}
	if maxTTL <= 0 {
		return fmt.Errorf("%w: fleet lease ceiling is not configured", ErrInvalidRequest)
	}
	if purpose := strings.TrimSpace(r.Purpose); purpose != "" && !purposeRE.MatchString(purpose) {
		return fmt.Errorf("%w: purpose must be a short label", ErrInvalidRequest)
	}
	if key := strings.TrimSpace(r.IdempotencyKey); key != "" && !idempotencyRE.MatchString(key) {
		return fmt.Errorf("%w: idempotency_key must be a short label", ErrInvalidRequest)
	}
	if len(r.Annotations) > maxLeaseAnnotations {
		return fmt.Errorf("%w: at most %d annotations are allowed", ErrInvalidRequest, maxLeaseAnnotations)
	}
	for key, value := range r.Annotations {
		if !annotationKeyRE.MatchString(key) {
			return fmt.Errorf("%w: annotation key %q is invalid", ErrInvalidRequest, key)
		}
		if len(value) > maxAnnotationValueLen || strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 }) {
			return fmt.Errorf("%w: annotation %q is too long or contains control characters", ErrInvalidRequest, key)
		}
	}

	return nil
}

func (r Request) effectiveTTL(capability plugin.LeasesCapability, maxTTL time.Duration) time.Duration {
	ttl := time.Duration(r.TTLSeconds) * time.Second
	if ceiling := time.Duration(capability.MaxTTLSeconds) * time.Second; ceiling > 0 && ttl > ceiling {
		ttl = ceiling
	}
	if ttl > maxTTL {
		ttl = maxTTL
	}

	return ttl
}

func (r Request) effectiveCPU(capability plugin.LeasesCapability) int {
	cpu := r.CPU
	if cpu <= 0 {
		cpu = 1
	}
	if capability.MaxCPU > 0 && cpu > capability.MaxCPU {
		cpu = capability.MaxCPU
	}

	return cpu
}

func (r Request) effectiveMemoryMB(capability plugin.LeasesCapability) int {
	memory := r.MemoryMB
	if memory <= 0 {
		memory = 1024
	}
	if capability.MaxMemoryMB > 0 && memory > capability.MaxMemoryMB {
		memory = capability.MaxMemoryMB
	}

	return memory
}

// leaseName builds a deterministic, readable instance name. The plugin id and a
// short server-generated suffix make an orphan easy to trace back.
func leaseName(prefix, pluginID, id string) string {
	base := strings.TrimSpace(prefix)
	if base == "" {
		base = "lease"
	}
	suffix := id
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	name := fmt.Sprintf("%s-%s-%s", base, pluginID, suffix)
	if len(name) <= 63 {
		return name
	}
	// Keep the prefix and the suffix; the plugin id is the compressible part.
	room := 63 - len(base) - len(suffix) - 2
	if room < 1 {
		return name[len(name)-63:]
	}

	return fmt.Sprintf("%s-%s-%s", base, pluginID[:room], suffix)
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}

	return false
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}

	return value[:limit]
}
