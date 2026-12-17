package pluginlease

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mickeyzzc/incus-fleet/internal/instances"
	"github.com/mickeyzzc/incus-fleet/internal/plugin"
	"github.com/mickeyzzc/incus-fleet/internal/store"
)

type stubPlugin struct{ manifest plugin.Manifest }

func (p stubPlugin) Manifest() plugin.Manifest   { return p.manifest }
func (p stubPlugin) Init(plugin.Host) error      { return nil }
func (p stubPlugin) Start(context.Context) error { return nil }
func (p stubPlugin) Close() error                { return nil }

type fakeManifests struct{ items map[string]plugin.Manifest }

func (f *fakeManifests) Get(id string) (plugin.Plugin, bool) {
	manifest, ok := f.items[id]
	if !ok {
		return nil, false
	}

	return stubPlugin{manifest: manifest}, true
}

var errReap = errors.New("reap delete failed")

type fakeOps struct {
	created   []instances.CreateRequest
	cloned    []instances.CloneRequest
	deleted   []string
	createErr error
	deleteErr error
}

func (f *fakeOps) Create(_ context.Context, _ string, req instances.CreateRequest) (instances.Detail, error) {
	f.created = append(f.created, req)
	if f.createErr != nil {
		return instances.Detail{}, f.createErr
	}

	return instances.Detail{}, nil
}

func (f *fakeOps) CloneInstance(_ context.Context, _ string, _ string, req instances.CloneRequest) (instances.Detail, error) {
	f.cloned = append(f.cloned, req)
	if f.createErr != nil {
		return instances.Detail{}, f.createErr
	}

	return instances.Detail{}, nil
}

func (f *fakeOps) ResolveImageFingerprint(_ string, image string) (string, error) {
	return "fp:" + image, nil
}

func (f *fakeOps) Get(_ string, _ string) (instances.Detail, error) {
	return instances.Detail{Summary: instances.Summary{Location: "member-a"}}, nil
}

func (f *fakeOps) Delete(_ context.Context, _ string, name string, _, _ bool) error {
	f.deleted = append(f.deleted, name)
	return f.deleteErr
}

func testCapability() plugin.LeasesCapability {
	return plugin.LeasesCapability{
		Images:        []string{"runner-amd64"},
		CloneFrom:     []string{"runner-template"},
		MaxConcurrent: 2,
		MaxCPU:        4,
		MaxMemoryMB:   4096,
		MaxTTLSeconds: 1800,
		NamePrefix:    "job",
	}
}

func testManifest(id string, capability plugin.LeasesCapability) plugin.Manifest {
	return plugin.Manifest{
		Schema: plugin.SchemaV1, ID: id, Name: id, Version: "1.0.0", Tier: plugin.TierCommunity,
		Capabilities: plugin.Capabilities{Leases: capability},
	}
}

func newTestService(t *testing.T, cfg Config) (*Service, *store.SQLStore, *fakeOps) {
	t.Helper()
	st, err := store.Open(context.Background(), "sqlite", ":memory:")
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.CreateInstalledPlugin(context.Background(), &store.InstalledPlugin{
		ID: "runner", Name: "Runner", Upstream: "http://192.0.2.10:8080",
		UIPath: "/plugin/runner", Role: "viewer", Cluster: "c1",
		Instance: "runner-manager", Enabled: true,
	}); err != nil {
		t.Fatalf("create installed plugin: %v", err)
	}

	manifests := &fakeManifests{items: map[string]plugin.Manifest{
		"runner": testManifest("runner", testCapability()),
		"plain":  testManifest("plain", plugin.LeasesCapability{}),
	}}
	ops := &fakeOps{}
	cfg.Enabled = true
	if cfg.Network == "" {
		cfg.Network = "incusbr0"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	return New(st, manifests, ops, cfg), st, ops
}

func TestCreateProvisionsEphemeralWorker(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	svc, st, ops := newTestService(t, Config{
		MaxTTL: time.Hour,
		Clock:  func() time.Time { return now },
	})

	lease, err := svc.Create(context.Background(), "runner", Request{
		Image: "runner-amd64", CPU: 4, MemoryMB: 4096, RootDiskSize: "40GiB", TTLSeconds: 7200,
		Purpose: "gitea-job", IdempotencyKey: "job:42",
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if lease.State != store.PluginLeaseRunning {
		t.Fatalf("state = %q", lease.State)
	}
	if lease.CPU != 4 || lease.MemoryMB != 4096 || lease.TTLSeconds != 1800 {
		t.Fatalf("granted size/ttl = cpu %d mem %d ttl %d", lease.CPU, lease.MemoryMB, lease.TTLSeconds)
	}
	if !strings.HasPrefix(lease.Instance, "job-runner-") {
		t.Fatalf("instance name = %q", lease.Instance)
	}
	if len(ops.created) != 1 {
		t.Fatalf("instances created = %d", len(ops.created))
	}
	created := ops.created[0]
	if !created.Ephemeral {
		t.Fatal("lease instance must be ephemeral")
	}
	if created.Network != "incusbr0" || created.StoragePool != "default" {
		t.Fatalf("network/pool = %q/%q", created.Network, created.StoragePool)
	}
	if created.RootDiskSize != "40GiB" {
		t.Fatalf("root disk = %q, want 40GiB", created.RootDiskSize)
	}
	if created.Member != "member-a" {
		t.Fatalf("member = %q, want plugin member", created.Member)
	}
	if created.Config["user.fleet.lease"] != lease.ID {
		t.Fatalf("lease marker = %#v", created.Config)
	}
	if !lease.ExpiresAt.Equal(now.Add(30 * time.Minute)) {
		t.Fatalf("expires_at = %s", lease.ExpiresAt)
	}

	audit, err := st.ListHostAudit(context.Background(), "c1", "", 10)
	if err != nil || len(audit) == 0 {
		t.Fatalf("audit = %#v err=%v", audit, err)
	}
	if audit[0].Action != "plugin.lease.create" || audit[0].Actor != "plugin:runner" {
		t.Fatalf("audit entry = %#v", audit[0])
	}
}

func TestCreateRejectsImageOutsideAllowlist(t *testing.T) {
	svc, _, ops := newTestService(t, Config{MaxTTL: time.Hour})
	if _, err := svc.Create(context.Background(), "runner", Request{
		Image: "debian/13", TTLSeconds: 60,
	}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("error = %v", err)
	}
	if len(ops.created) != 0 {
		t.Fatal("rejected lease must not create an instance")
	}
}

func TestCreateRequiresCapability(t *testing.T) {
	svc, _, _ := newTestService(t, Config{MaxTTL: time.Hour})
	if _, err := svc.Create(context.Background(), "plain", Request{Image: "runner-amd64", TTLSeconds: 60}); !errors.Is(err, ErrCapabilityNotDeclared) {
		t.Fatalf("error = %v", err)
	}
	if _, err := svc.Create(context.Background(), "missing", Request{Image: "runner-amd64", TTLSeconds: 60}); !errors.Is(err, ErrCapabilityNotDeclared) {
		t.Fatalf("unknown plugin error = %v", err)
	}
}

func TestCreateIsIdempotent(t *testing.T) {
	svc, _, ops := newTestService(t, Config{MaxTTL: time.Hour})
	first, err := svc.Create(context.Background(), "runner", Request{
		Image: "runner-amd64", TTLSeconds: 60, IdempotencyKey: "job:7",
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.Create(context.Background(), "runner", Request{
		Image: "runner-amd64", TTLSeconds: 60, IdempotencyKey: "job:7",
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID {
		t.Fatalf("ids = %s / %s", first.ID, second.ID)
	}
	if len(ops.created) != 1 {
		t.Fatalf("instances created = %d", len(ops.created))
	}
}

func TestCreateEnforcesQuota(t *testing.T) {
	svc, _, _ := newTestService(t, Config{MaxTTL: time.Hour})
	for i := 0; i < 2; i++ {
		if _, err := svc.Create(context.Background(), "runner", Request{
			Image: "runner-amd64", CPU: 1, MemoryMB: 512, TTLSeconds: 60,
		}); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if _, err := svc.Create(context.Background(), "runner", Request{
		Image: "runner-amd64", CPU: 1, MemoryMB: 512, TTLSeconds: 60,
	}); !errors.Is(err, store.ErrLeaseQuota) {
		t.Fatalf("third create error = %v", err)
	}
}

func TestCreateFromTemplateClones(t *testing.T) {
	svc, _, ops := newTestService(t, Config{MaxTTL: time.Hour})
	if _, err := svc.Create(context.Background(), "runner", Request{
		CloneFrom: "runner-template", TTLSeconds: 60,
	}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if len(ops.cloned) != 1 || ops.cloned[0].Target == "" || ops.cloned[0].Start == nil || !*ops.cloned[0].Start {
		t.Fatalf("clone request = %#v", ops.cloned)
	}
	if !ops.cloned[0].Ephemeral {
		t.Fatal("clone must be ephemeral")
	}
	if len(ops.created) != 0 {
		t.Fatal("template lease must not create a plain instance")
	}
}

func TestCreateFailureMarksLeaseFailed(t *testing.T) {
	svc, st, ops := newTestService(t, Config{MaxTTL: time.Hour})
	ops.createErr = errors.New("incus unavailable")
	lease, err := svc.Create(context.Background(), "runner", Request{
		Image: "runner-amd64", TTLSeconds: 60,
	})
	if err == nil || lease != nil {
		t.Fatalf("Create() = %#v, %v", lease, err)
	}
	leases, err := st.ListAllPluginLeases(context.Background(), true, 10)
	if err != nil || len(leases) != 1 {
		t.Fatalf("leases = %#v err=%v", leases, err)
	}
	if leases[0].State != store.PluginLeaseFailed {
		t.Fatalf("state = %q", leases[0].State)
	}
}

func TestReleaseIsIdempotent(t *testing.T) {
	svc, _, ops := newTestService(t, Config{MaxTTL: time.Hour})
	lease, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Release(context.Background(), "runner", lease.ID, false); err != nil {
		t.Fatalf("Release() error = %v", err)
	}
	if err := svc.Release(context.Background(), "runner", lease.ID, false); err != nil {
		t.Fatalf("second Release() error = %v", err)
	}
	if len(ops.deleted) != 1 {
		t.Fatalf("delete calls = %d", len(ops.deleted))
	}
	if _, err := svc.Get(context.Background(), "other", lease.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign Get() error = %v", err)
	}
}

func TestReleaseKeepsLeaseWhenDeleteFails(t *testing.T) {
	svc, st, ops := newTestService(t, Config{MaxTTL: time.Hour})
	lease, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	ops.deleteErr = errors.New("busy")
	if err := svc.Release(context.Background(), "runner", lease.ID, false); err == nil {
		t.Fatal("Release() should fail")
	}
	stored, err := st.GetPluginLease(context.Background(), lease.ID)
	if err != nil || stored.State != store.PluginLeaseRunning {
		t.Fatalf("stored = %#v err=%v", stored, err)
	}
}

func TestReapExpiresLeases(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	current := now
	svc, st, ops := newTestService(t, Config{
		MaxTTL: time.Hour,
		Clock:  func() time.Time { return current },
	})
	lease, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	reaped, err := svc.Reap(context.Background())
	if err != nil || reaped != 0 {
		t.Fatalf("early reap = %d, %v", reaped, err)
	}
	current = now.Add(2 * time.Minute)
	reaped, err = svc.Reap(context.Background())
	if err != nil || reaped != 1 {
		t.Fatalf("reap = %d, %v", reaped, err)
	}
	stored, err := st.GetPluginLease(context.Background(), lease.ID)
	if err != nil || stored.State != store.PluginLeaseExpired {
		t.Fatalf("stored = %#v err=%v", stored, err)
	}
	if len(ops.deleted) != 1 {
		t.Fatalf("delete calls = %d", len(ops.deleted))
	}
}

func TestUsageReportsBudget(t *testing.T) {
	svc, _, _ := newTestService(t, Config{MaxTTL: time.Hour})
	if _, err := svc.Create(context.Background(), "runner", Request{
		Image: "runner-amd64", CPU: 2, MemoryMB: 2048, TTLSeconds: 60,
	}); err != nil {
		t.Fatal(err)
	}
	usage, err := svc.Usage(context.Background(), "runner")
	if err != nil {
		t.Fatal(err)
	}
	if !usage.Enabled || usage.Active != 1 || usage.CPU != 2 || usage.MemoryMB != 2048 {
		t.Fatalf("usage = %#v", usage)
	}
	if usage.MaxConcurrent != 2 || usage.MaxCPU != 4 || usage.MaxMemoryMB != 4096 {
		t.Fatalf("ceiling = %#v", usage)
	}
}

func TestLeaseNameStaysWithPrefixAndSuffix(t *testing.T) {
	name := leaseName("job", "runner", "abcdef1234567890")
	if name != "job-runner-abcdef12" {
		t.Fatalf("name = %q", name)
	}
	long := leaseName("job", "a-very-long-plugin-identifier-that-eats-the-budget", "abcdef1234567890")
	if len(long) > 63 {
		t.Fatalf("name length = %d", len(long))
	}
}

// TestContractServesASecondConsumer exercises the same lease contract with a
// non-CI workload. If this ever needs a new field, the capability is not
// generic enough and the manifest schema must grow deliberately.
func TestContractServesASecondConsumer(t *testing.T) {
	svc, st, ops := newTestService(t, Config{MaxTTL: time.Hour})
	manifests := svc.manifests.(*fakeManifests)
	manifests.items["scanner"] = testManifest("scanner", plugin.LeasesCapability{
		Images: []string{"scanner-amd64"}, MaxConcurrent: 2,
		MaxCPU: 4, MaxMemoryMB: 4096, MaxTTLSeconds: 900, NamePrefix: "scan",
	})
	if err := st.CreateInstalledPlugin(context.Background(), &store.InstalledPlugin{
		ID: "scanner", Name: "Scanner", Upstream: "http://192.0.2.11:8080",
		UIPath: "/plugin/scanner", Role: "viewer", Cluster: "c1", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	lease, err := svc.Create(context.Background(), "scanner", Request{
		Image: "scanner-amd64", CPU: 1, MemoryMB: 512, TTLSeconds: 900,
		Purpose: "scan", Annotations: map[string]string{"subnet": "192.0.2.0/24"},
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if lease.Purpose != "scan" || lease.Annotations["subnet"] != "192.0.2.0/24" {
		t.Fatalf("lease = %#v", lease)
	}
	if len(ops.created) != 1 || !ops.created[0].Ephemeral {
		t.Fatalf("created = %#v", ops.created)
	}
	if err := svc.Release(context.Background(), "scanner", lease.ID, false); err != nil {
		t.Fatalf("Release() error = %v", err)
	}
}

func TestCreateResolvesImageFingerprint(t *testing.T) {
	svc, _, ops := newTestService(t, Config{MaxTTL: time.Hour})
	if _, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	if len(ops.created) != 1 || ops.created[0].Image != "fp:runner-amd64" {
		t.Fatalf("created = %#v", ops.created)
	}
}

func TestFailedLeaseRetriesOnSameIdempotencyKey(t *testing.T) {
	svc, _, ops := newTestService(t, Config{MaxTTL: time.Hour})
	ops.createErr = errors.New("image not found")
	if _, err := svc.Create(context.Background(), "runner", Request{
		Image: "runner-amd64", TTLSeconds: 60, IdempotencyKey: "job:9",
	}); err == nil {
		t.Fatal("expected first attempt to fail")
	}
	ops.createErr = nil
	lease, err := svc.Create(context.Background(), "runner", Request{
		Image: "runner-amd64", TTLSeconds: 60, IdempotencyKey: "job:9",
	})
	if err != nil {
		t.Fatalf("retry error = %v", err)
	}
	if lease.State != store.PluginLeaseRunning || len(ops.created) != 2 {
		t.Fatalf("lease = %#v created=%d", lease, len(ops.created))
	}
	if ops.created[1].Member != "member-a" {
		t.Fatalf("worker not co-located with plugin: member=%q", ops.created[1].Member)
	}
	// Releasing finishes the lease; the next poll for the same job requeues it
	// instead of returning the dead lease.
	if err := svc.Release(context.Background(), "runner", lease.ID, false); err != nil {
		t.Fatal(err)
	}
	again, err := svc.Create(context.Background(), "runner", Request{
		Image: "runner-amd64", TTLSeconds: 60, IdempotencyKey: "job:9",
	})
	if err != nil || again.State != store.PluginLeaseRunning || len(ops.created) != 3 {
		t.Fatalf("requeue after release: lease=%#v err=%v created=%d", again, err, len(ops.created))
	}
	snapshot := svc.MetricsSnapshot()
	ok := false
	for _, entry := range snapshot.Admissions {
		if entry.Plugin == "runner" && entry.Result == ResultOK && entry.Count == 2 {
			ok = true
		}
	}
	if !ok {
		t.Fatalf("admissions = %#v", snapshot.Admissions)
	}
}

func TestCreateRejectsInvalidRequest(t *testing.T) {
	svc, _, _ := newTestService(t, Config{MaxTTL: time.Hour})
	cases := []Request{
		{TTLSeconds: 60},
		{Image: "runner-amd64", CPU: 8, TTLSeconds: 60},
		{Image: "runner-amd64", RootDiskSize: "huge", TTLSeconds: 60},
		{Image: "runner-amd64", RootDiskSize: "0GiB", TTLSeconds: 60},
		{Image: "runner-amd64", TTLSeconds: 0},
		{Image: "runner-amd64", TTLSeconds: 60, Purpose: "bad purpose!"},
		{Image: "runner-amd64", TTLSeconds: 60, Annotations: map[string]string{"UPPER": "x"}},
	}
	for i, req := range cases {
		if _, err := svc.Create(context.Background(), "runner", req); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("case %d error = %v", i, err)
		}
	}
}

func TestNewAppliesDefaults(t *testing.T) {
	st, err := store.Open(context.Background(), "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	svc := New(st, &fakeManifests{}, &fakeOps{}, Config{})
	if svc.cfg.MaxTTL != time.Hour || svc.cfg.StoragePool != "default" || svc.cfg.ReapInterval != 30*time.Second {
		t.Fatalf("defaults = %#v", svc.cfg)
	}
	if svc.cfg.Logger == nil || svc.cfg.Clock == nil {
		t.Fatalf("logger/clock = %#v", svc.cfg)
	}
	if svc.Enabled() {
		t.Fatal("leases defaulted to enabled")
	}
}

func TestDisabledServiceRejectsCreate(t *testing.T) {
	st, err := store.Open(context.Background(), "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	svc := New(st, &fakeManifests{}, &fakeOps{}, Config{Enabled: false})
	if _, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("error = %v", err)
	}
}

func TestListAndOperatorView(t *testing.T) {
	svc, _, _ := newTestService(t, Config{MaxTTL: time.Hour})
	if !svc.Enabled() {
		t.Fatal("service should be enabled")
	}
	if _, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	leases, err := svc.List(context.Background(), "runner", true)
	if err != nil || len(leases) != 1 {
		t.Fatalf("plugin list = %#v err=%v", leases, err)
	}
	all, err := svc.List(context.Background(), "", true)
	if err != nil || len(all) != 1 {
		t.Fatalf("operator list = %#v err=%v", all, err)
	}
}

func TestCapabilityBranches(t *testing.T) {
	svc, st, _ := newTestService(t, Config{MaxTTL: time.Hour})
	manifests := svc.manifests.(*fakeManifests)
	manifests.items["stray"] = testManifest("stray", testCapability())
	if _, err := svc.Create(context.Background(), "stray", Request{Image: "runner-amd64", TTLSeconds: 60}); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("uninstalled error = %v", err)
	}
	if err := st.CreateInstalledPlugin(context.Background(), &store.InstalledPlugin{
		ID: "stray", Name: "Stray", Upstream: "http://192.0.2.12:8080",
		UIPath: "/plugin/stray", Role: "viewer", Cluster: "", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(context.Background(), "stray", Request{Image: "runner-amd64", TTLSeconds: 60}); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("clusterless error = %v", err)
	}
}

func TestCreateRequiresConfiguredNetwork(t *testing.T) {
	st, err := store.Open(context.Background(), "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	manifests := &fakeManifests{items: map[string]plugin.Manifest{"runner": testManifest("runner", testCapability())}}
	if err := st.CreateInstalledPlugin(context.Background(), &store.InstalledPlugin{
		ID: "runner", Name: "Runner", Upstream: "http://192.0.2.10:8080",
		UIPath: "/plugin/runner", Role: "viewer", Cluster: "c1",
		Instance: "runner-manager", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	svc := New(st, manifests, &fakeOps{}, Config{Enabled: true, Network: " "})
	if _, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60}); !errors.Is(err, ErrNetworkUnconfigured) {
		t.Fatalf("error = %v", err)
	}
}

func TestReapRetriesWhenDeleteFails(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	current := now
	svc, st, ops := newTestService(t, Config{MaxTTL: time.Hour, Clock: func() time.Time { return current }})
	lease, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	ops.deleteErr = errors.New("busy")
	current = now.Add(2 * time.Minute)
	reaped, err := svc.Reap(context.Background())
	if err != nil || reaped != 0 {
		t.Fatalf("reap = %d, %v", reaped, err)
	}
	stored, err := st.GetPluginLease(context.Background(), lease.ID)
	if err != nil || stored.State != store.PluginLeaseRunning {
		t.Fatalf("stored = %#v err=%v", stored, err)
	}
	if !strings.Contains(stored.Detail, "reap failed") {
		t.Fatalf("detail = %q", stored.Detail)
	}
}

func TestRunReaperStopsOnCancel(t *testing.T) {
	svc, _, _ := newTestService(t, Config{MaxTTL: time.Hour, ReapInterval: 5 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.RunReaper(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunReaper did not stop")
	}
}

func TestPublishEmitsLeaseEvents(t *testing.T) {
	events := make([]string, 0, 2)
	svc, _, _ := newTestService(t, Config{
		MaxTTL: time.Hour,
		Events: func(_ context.Context, typ, _ string) { events = append(events, typ) },
	})
	lease, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Release(context.Background(), "runner", lease.ID, false); err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0] != plugin.EventLeaseCreated || events[1] != plugin.EventLeaseReleased {
		t.Fatalf("events = %#v", events)
	}
}

func TestCreateAppliesDefaultSize(t *testing.T) {
	svc, _, ops := newTestService(t, Config{MaxTTL: time.Hour})
	lease, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if lease.CPU != 1 || lease.MemoryMB != 1024 {
		t.Fatalf("size = %d/%d", lease.CPU, lease.MemoryMB)
	}
	if ops.created[0].Memory != "1024MiB" {
		t.Fatalf("memory request = %q", ops.created[0].Memory)
	}
}

func TestValidateAdditionalBranches(t *testing.T) {
	svc, _, _ := newTestService(t, Config{MaxTTL: time.Hour})
	cases := []Request{
		{Image: "runner-amd64", TTLSeconds: 60, CloneFrom: "not-allowed"},
		{Image: "runner-amd64", TTLSeconds: 60, IdempotencyKey: "-bad"},
		{Image: "runner-amd64", TTLSeconds: 60, Annotations: map[string]string{"k": strings.Repeat("x", 300)}},
		{Image: "runner-amd64", TTLSeconds: 60, Annotations: map[string]string{"k": "bad\x01value"}},
		{Image: "runner-amd64", TTLSeconds: 60, Annotations: map[string]string{
			"a": "1", "b": "1", "c": "1", "d": "1", "e": "1", "f": "1", "g": "1", "h": "1", "i": "1",
		}},
	}
	for i, req := range cases {
		if _, err := svc.Create(context.Background(), "runner", req); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("case %d error = %v", i, err)
		}
	}
}

func TestLeaseNameHandlesVeryLongPluginID(t *testing.T) {
	name := leaseName("job", strings.Repeat("plugin", 12), "abcdef1234567890")
	if len(name) > 63 {
		t.Fatalf("name length = %d", len(name))
	}
	if !strings.HasPrefix(name, "job-") {
		t.Fatalf("name = %q", name)
	}
	if got := truncate("abcdef", 3); got != "abc" {
		t.Fatalf("truncate = %q", got)
	}
}

func TestStoreFailuresSurface(t *testing.T) {
	svc, st, _ := newTestService(t, Config{MaxTTL: time.Hour})
	lease, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Usage(context.Background(), "runner"); err == nil {
		t.Fatal("Usage() should fail on a closed store")
	}
	if _, err := svc.List(context.Background(), "runner", true); err == nil {
		t.Fatal("List() should fail on a closed store")
	}
	if _, err := svc.Get(context.Background(), "runner", lease.ID); err == nil {
		t.Fatal("Get() should fail on a closed store")
	}
	if err := svc.Release(context.Background(), "runner", lease.ID, false); err == nil {
		t.Fatal("Release() should fail when the state update fails")
	}
	if _, err := svc.Reap(context.Background()); err == nil {
		t.Fatal("Reap() should fail on a closed store")
	}
	if _, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60}); err == nil {
		t.Fatal("Create() should fail on a closed store")
	}
}

func TestLeaseNameDefaultsAndTTLClamp(t *testing.T) {
	if got := leaseName("", "runner", "abcdef1234567890"); got != "lease-runner-abcdef12" {
		t.Fatalf("default prefix name = %q", got)
	}

	svc, _, _ := newTestService(t, Config{MaxTTL: 60 * time.Second})
	manifests := svc.manifests.(*fakeManifests)
	capability := testCapability()
	capability.MaxTTLSeconds = 3600
	manifests.items["runner"] = testManifest("runner", capability)

	lease, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	if lease.TTLSeconds != 60 {
		t.Fatalf("ttl = %d", lease.TTLSeconds)
	}
}

// cancellingOps cancels the caller's context while the instance is being
// created, mimicking a client that times out while a large worker image
// unpacks. Provisioning must still finish under the detached context.
type cancellingOps struct {
	*fakeOps
	cancel context.CancelFunc
}

func (o *cancellingOps) Create(ctx context.Context, cluster string, req instances.CreateRequest) (instances.Detail, error) {
	o.cancel()
	if err := ctx.Err(); err != nil {
		return instances.Detail{}, err
	}

	return o.fakeOps.Create(ctx, cluster, req)
}

func TestCreateSurvivesCallerCancellation(t *testing.T) {
	svc, _, baseOps := newTestService(t, Config{MaxTTL: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	svc.ops = &cancellingOps{fakeOps: baseOps, cancel: cancel}

	lease, err := svc.Create(ctx, "runner", Request{Image: "runner-amd64", TTLSeconds: 60})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if lease.State != store.PluginLeaseRunning {
		t.Fatalf("lease state = %q", lease.State)
	}
	stored, err := svc.Get(context.Background(), "runner", lease.ID)
	if err != nil || stored.State != store.PluginLeaseRunning {
		t.Fatalf("stored lease = %#v err=%v", stored, err)
	}
}
