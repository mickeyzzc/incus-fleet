package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/mickeyzzc/incus-fleet/internal/auth"
	"github.com/mickeyzzc/incus-fleet/internal/config"
	"github.com/mickeyzzc/incus-fleet/internal/instances"
	"github.com/mickeyzzc/incus-fleet/internal/plugin"
	"github.com/mickeyzzc/incus-fleet/internal/pluginlease"
	"github.com/mickeyzzc/incus-fleet/internal/store"
	"github.com/mickeyzzc/incus-fleet/internal/testutil/incusfake"
)

type leaseStubPlugin struct{ manifest plugin.Manifest }

func (p leaseStubPlugin) Manifest() plugin.Manifest   { return p.manifest }
func (p leaseStubPlugin) Init(plugin.Host) error      { return nil }
func (p leaseStubPlugin) Start(context.Context) error { return nil }
func (p leaseStubPlugin) Close() error                { return nil }

type leaseFakes struct {
	manifests map[string]plugin.Manifest
	created   []instances.CreateRequest
	deleted   []string
}

func (f *leaseFakes) Get(id string) (plugin.Plugin, bool) {
	manifest, ok := f.manifests[id]
	if !ok {
		return nil, false
	}

	return leaseStubPlugin{manifest: manifest}, true
}

func (f *leaseFakes) Create(_ context.Context, _ string, req instances.CreateRequest) (instances.Detail, error) {
	f.created = append(f.created, req)
	return instances.Detail{}, nil
}

func (f *leaseFakes) CloneInstance(context.Context, string, string, instances.CloneRequest) (instances.Detail, error) {
	return instances.Detail{}, nil
}

func (f *leaseFakes) ResolveImageFingerprint(_ string, image string) (string, error) {
	return "fp:" + image, nil
}

// leaseOps adds the instance-side Get the lease service needs; leaseFakes
// already satisfies the manifest source's Get(id) with a different signature.
type leaseOps struct{ *leaseFakes }

func (o leaseOps) Get(_ string, _ string) (instances.Detail, error) {
	return instances.Detail{Summary: instances.Summary{Location: "member-a"}}, nil
}

func (f *leaseFakes) Delete(_ context.Context, _ string, name string, _, _ bool) error {
	f.deleted = append(f.deleted, name)
	return nil
}

func leaseHTTPManifest(id string, capability plugin.LeasesCapability) plugin.Manifest {
	return plugin.Manifest{
		Schema: plugin.SchemaV1, ID: id, Name: id, Version: "1.0.0", Tier: plugin.TierCommunity,
		Capabilities: plugin.Capabilities{Leases: capability},
	}
}

func leaseHTTPCapability() plugin.LeasesCapability {
	return plugin.LeasesCapability{
		Images: []string{"runner-amd64"}, MaxConcurrent: 2, MaxCPU: 4,
		MaxMemoryMB: 4096, MaxTTLSeconds: 1800, NamePrefix: "job",
	}
}

// newLeaseFixture wires the lease service into the standard API fixture. The
// instance and manifest sides are fakes; the store is the real SQLite one.
func newLeaseFixture(t *testing.T, authn *auth.Authenticator) (*apiFixture, *leaseFakes) {
	t.Helper()
	fakes := &leaseFakes{manifests: map[string]plugin.Manifest{
		"runner": leaseHTTPManifest("runner", leaseHTTPCapability()),
		"plain":  leaseHTTPManifest("plain", plugin.LeasesCapability{}),
		"scanner": leaseHTTPManifest("scanner", plugin.LeasesCapability{
			Images: []string{"scanner-amd64"}, MaxConcurrent: 2,
			MaxCPU: 4, MaxMemoryMB: 4096, MaxTTLSeconds: 900, NamePrefix: "scan",
		}),
	}}
	f := newAPIFixtureWithDeps(t, &incusfake.Server{}, &incusfake.Server{}, authn, func(d *Deps) {
		d.Plugins = config.PluginsConfig{Enabled: true}
		if err := d.Store.CreateInstalledPlugin(context.Background(), &store.InstalledPlugin{
			ID: "runner", Name: "Runner", Upstream: "http://192.0.2.10:8080",
			UIPath: "/plugin/runner", Role: "viewer", Cluster: "c1", Enabled: true,
		}); err != nil {
			t.Fatalf("create installed plugin: %v", err)
		}
		if err := d.Store.CreateInstalledPlugin(context.Background(), &store.InstalledPlugin{
			ID: "scanner", Name: "Scanner", Upstream: "http://192.0.2.11:8080",
			UIPath: "/plugin/scanner", Role: "viewer", Cluster: "c1", Enabled: true,
		}); err != nil {
			t.Fatalf("create installed scanner: %v", err)
		}
		d.Leases = pluginlease.New(d.Store, fakes, leaseOps{fakes}, pluginlease.Config{
			Enabled: true, Network: "incusbr0", StoragePool: "default",
			MaxTTL: time.Hour, ReapInterval: time.Minute,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
	})

	return f, fakes
}

func TestPluginLeaseRoutes(t *testing.T) {
	f, fakes := newLeaseFixture(t, nil)
	cookie := f.login(t)

	rec := f.request(t, http.MethodPost, "/api/v1/plugins/runner/leases", map[string]any{
		"image": "runner-amd64", "ttl_seconds": 60, "purpose": "job", "idempotency_key": "job:1",
	}, cookie, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d body=%s", rec.Code, rec.Body.String())
	}
	var lease leaseView
	if err := json.Unmarshal(rec.Body.Bytes(), &lease); err != nil {
		t.Fatal(err)
	}
	if lease.State != store.PluginLeaseRunning || lease.Instance == "" {
		t.Fatalf("lease = %#v", lease)
	}
	if len(fakes.created) != 1 || !fakes.created[0].Ephemeral {
		t.Fatalf("created = %#v", fakes.created)
	}

	list := f.request(t, http.MethodGet, "/api/v1/plugins/runner/leases", nil, cookie, "")
	if list.Code != http.StatusOK {
		t.Fatalf("list = %d body=%s", list.Code, list.Body.String())
	}
	var payload struct {
		Leases []leaseView       `json:"leases"`
		Usage  pluginlease.Usage `json:"usage"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Leases) != 1 || payload.Usage.Active != 1 || payload.Usage.MaxConcurrent != 2 {
		t.Fatalf("payload = %#v", payload)
	}

	get := f.request(t, http.MethodGet, "/api/v1/plugins/runner/leases/"+lease.ID, nil, cookie, "")
	if get.Code != http.StatusOK {
		t.Fatalf("get = %d", get.Code)
	}

	del := f.request(t, http.MethodDelete, "/api/v1/plugins/runner/leases/"+lease.ID, nil, cookie, "")
	if del.Code != http.StatusNoContent {
		t.Fatalf("delete = %d body=%s", del.Code, del.Body.String())
	}
	if len(fakes.deleted) != 1 {
		t.Fatalf("deleted = %#v", fakes.deleted)
	}
	after := f.request(t, http.MethodGet, "/api/v1/plugins/runner/leases/"+lease.ID, nil, cookie, "")
	var released leaseView
	if err := json.Unmarshal(after.Body.Bytes(), &released); err != nil {
		t.Fatal(err)
	}
	if released.State != store.PluginLeaseReleased {
		t.Fatalf("state = %q", released.State)
	}

	// Operators can see every plugin's leases and force a release.
	all := f.request(t, http.MethodGet, "/api/v1/leases", nil, cookie, "")
	if all.Code != http.StatusOK {
		t.Fatalf("all leases = %d", all.Code)
	}

	// The detail endpoint carries the process-lifetime counters; the +Inf
	// histogram bucket must serialise as "+Inf", not fail the whole response.
	detail := f.request(t, http.MethodGet, "/api/v1/plugins/runner", nil, cookie, "")
	if detail.Code != http.StatusOK {
		t.Fatalf("detail = %d body=%s", detail.Code, detail.Body.String())
	}
	var descriptor struct {
		LeaseMetrics *pluginlease.MetricsSnapshot `json:"lease_metrics"`
	}
	if err := json.Unmarshal(detail.Body.Bytes(), &descriptor); err != nil {
		t.Fatal(err)
	}
	if descriptor.LeaseMetrics == nil || len(descriptor.LeaseMetrics.Admissions) == 0 {
		t.Fatalf("lease metrics = %#v", descriptor.LeaseMetrics)
	}
	if descriptor.LeaseMetrics.Admissions[0].Count == 0 {
		t.Fatalf("admission count = %#v", descriptor.LeaseMetrics.Admissions[0])
	}
}

// TestLeaseAPIServesSecondConsumer drives the HTTP contract as a non-CI
// controller would: a scan worker is requested with a purpose and an
// annotation, listed, then released.
func TestLeaseAPIServesSecondConsumer(t *testing.T) {
	f, _ := newLeaseFixture(t, nil)
	cookie := f.login(t)

	created := f.request(t, http.MethodPost, "/api/v1/plugins/scanner/leases", map[string]any{
		"image": "scanner-amd64", "cpu": 1, "memory_mb": 512, "ttl_seconds": 300,
		"purpose": "scan", "annotations": map[string]string{"subnet": "192.0.2.0/24"},
	}, cookie, "")
	if created.Code != http.StatusCreated {
		t.Fatalf("create = %d body=%s", created.Code, created.Body.String())
	}
	var lease leaseView
	if err := json.Unmarshal(created.Body.Bytes(), &lease); err != nil {
		t.Fatal(err)
	}
	if lease.Purpose != "scan" || lease.Annotations["subnet"] != "192.0.2.0/24" {
		t.Fatalf("lease = %#v", lease)
	}

	listed := f.request(t, http.MethodGet, "/api/v1/plugins/scanner/leases", nil, cookie, "")
	if listed.Code != http.StatusOK {
		t.Fatalf("list = %d", listed.Code)
	}
	released := f.request(t, http.MethodDelete, "/api/v1/leases/"+lease.ID+"?force=1", nil, cookie, "")
	if released.Code != http.StatusNoContent {
		t.Fatalf("operator release = %d body=%s", released.Code, released.Body.String())
	}
}

func TestPluginLeaseQuotaReturns429(t *testing.T) {
	f, fakes := newLeaseFixture(t, nil)
	fakes.manifests["runner"] = leaseHTTPManifest("runner", plugin.LeasesCapability{
		Images: []string{"runner-amd64"}, MaxConcurrent: 1, MaxTTLSeconds: 600,
	})
	cookie := f.login(t)
	body := map[string]any{"image": "runner-amd64", "ttl_seconds": 60}
	if rec := f.request(t, http.MethodPost, "/api/v1/plugins/runner/leases", body, cookie, ""); rec.Code != http.StatusCreated {
		t.Fatalf("first = %d body=%s", rec.Code, rec.Body.String())
	}
	rec := f.request(t, http.MethodPost, "/api/v1/plugins/runner/leases", body, cookie, "")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload.Error.Code != "lease_quota_exceeded" {
		t.Fatalf("error = %q", payload.Error.Code)
	}
}

func TestPluginLeaseCapabilityAndAuth(t *testing.T) {
	f, _ := newLeaseFixture(t, nil)
	if rec := f.request(t, http.MethodGet, "/api/v1/plugins/runner/leases", nil, nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d", rec.Code)
	}

	cookie := f.login(t)
	rec := f.request(t, http.MethodPost, "/api/v1/plugins/plain/leases", map[string]any{
		"image": "runner-amd64", "ttl_seconds": 60,
	}, cookie, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("plain plugin = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload.Error.Code != "capability_not_declared" {
		t.Fatalf("error = %q", payload.Error.Code)
	}
}

func TestPluginLeaseTokenScopes(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	adapter := auth.NewStoreAdapter(st)
	authn := auth.New("secret", time.Hour, auth.WithTokenStore(adapter))

	_, writeSecret, err := authn.CreateAPIToken(ctx, auth.CreateTokenRequest{
		Name: "runner", UserID: "bootstrap",
		Scopes: []auth.Scope{auth.ScopeReadLeases, auth.ScopeWriteLeases},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, readSecret, err := authn.CreateAPIToken(ctx, auth.CreateTokenRequest{
		Name: "reader", UserID: "bootstrap", Scopes: []auth.Scope{auth.ScopeReadLeases},
	})
	if err != nil {
		t.Fatal(err)
	}

	f, _ := newLeaseFixture(t, authn)
	body := map[string]any{"image": "runner-amd64", "ttl_seconds": 60}
	if rec := f.request(t, http.MethodPost, "/api/v1/plugins/runner/leases", body, nil, readSecret); rec.Code != http.StatusForbidden {
		t.Fatalf("read token create = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := f.request(t, http.MethodPost, "/api/v1/plugins/runner/leases", body, nil, writeSecret); rec.Code != http.StatusCreated {
		t.Fatalf("write token create = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := f.request(t, http.MethodGet, "/api/v1/plugins/runner/leases", nil, nil, readSecret); rec.Code != http.StatusOK {
		t.Fatalf("read token list = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestInstanceWriteAcceptsScopedToken(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	adapter := auth.NewStoreAdapter(st)
	authn := auth.New("secret", time.Hour, auth.WithTokenStore(adapter))

	_, readSecret, err := authn.CreateAPIToken(ctx, auth.CreateTokenRequest{
		Name: "reader", UserID: "bootstrap", Scopes: []auth.Scope{auth.ScopeReadInstances},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, writeSecret, err := authn.CreateAPIToken(ctx, auth.CreateTokenRequest{
		Name: "writer", UserID: "bootstrap", Scopes: []auth.Scope{auth.ScopeWriteInstances},
	})
	if err != nil {
		t.Fatal(err)
	}

	f := newAPIFixtureWithAuth(t, &incusfake.Server{}, &incusfake.Server{}, authn)
	path := "/api/v1/clusters/c1/instances/missing"
	if rec := f.request(t, http.MethodDelete, path, nil, nil, readSecret); rec.Code != http.StatusForbidden {
		t.Fatalf("read token delete = %d body=%s", rec.Code, rec.Body.String())
	}
	rec := f.request(t, http.MethodDelete, path, nil, nil, writeSecret)
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
		t.Fatalf("write token delete = %d body=%s", rec.Code, rec.Body.String())
	}
}
