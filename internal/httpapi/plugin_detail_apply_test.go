package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/mickeyzzc/incus-fleet/internal/auth"
	"github.com/mickeyzzc/incus-fleet/internal/config"
	"github.com/mickeyzzc/incus-fleet/internal/plugin"
	"github.com/mickeyzzc/incus-fleet/internal/plugininstall"
	"github.com/mickeyzzc/incus-fleet/internal/store"
	"github.com/mickeyzzc/incus-fleet/internal/testutil/incusfake"
)

func TestPluginConfigReinjectsIntoInstance(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	adapter := auth.NewStoreAdapter(st)
	authn := auth.New("secret", time.Hour, auth.WithUserStore(adapter), auth.WithTokenStore(adapter))
	registry := plugin.New(plugin.WithWiringStore(st))
	for _, p := range plugin.BuiltinPlugins() {
		if err := registry.Register(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := registry.Start(ctx); err != nil {
		t.Fatal(err)
	}
	srv := &incusfake.Server{}
	f := newAPIFixtureWithDeps(t, srv, &incusfake.Server{}, authn, func(d *Deps) {
		d.Store = st
		d.Plugins = config.PluginsConfig{Enabled: true}
		d.Registry = registry
		d.Installer = plugininstall.New(plugininstall.Config{Store: st, Registry: registry})
	})
	cookie := f.login(t)
	if err := st.CreateInstalledPlugin(ctx, &store.InstalledPlugin{
		ID: "vm", Name: "vm", Upstream: "http://192.0.2.10:8428",
		Cluster: "c1", Instance: "fleet-vm", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	rec := f.request(t, http.MethodPut, "/api/v1/plugins/vm/config",
		`{"config":{"listen_port":"8429"}}`, cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("config apply = %d body=%s", rec.Code, rec.Body.String())
	}
	files := srv.CreateFileArgs()
	if len(files) == 0 {
		t.Fatal("config env file was not written to the plugin instance")
	}
	last := files[len(files)-1]
	if last.Path != "/etc/fleet-plugin/config.env" || !strings.Contains(string(last.Content), "listen_port='8429'") {
		t.Fatalf("config file = %#v", last)
	}
}

func TestPluginConfigAppliesStorageLimits(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	adapter := auth.NewStoreAdapter(st)
	authn := auth.New("secret", time.Hour, auth.WithUserStore(adapter), auth.WithTokenStore(adapter))
	registry := plugin.New(plugin.WithWiringStore(st))
	for _, p := range plugin.BuiltinPlugins() {
		if err := registry.Register(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := registry.Start(ctx); err != nil {
		t.Fatal(err)
	}
	srv := &incusfake.Server{Instance: &api.Instance{
		Name: "fleet-vmlogs",
		InstancePut: api.InstancePut{Config: api.ConfigMap{
			"oci.entrypoint": "/victoria-logs-prod -retentionPeriod=7d",
		}},
	}}
	f := newAPIFixtureWithDeps(t, srv, &incusfake.Server{}, authn, func(d *Deps) {
		d.Store = st
		d.Plugins = config.PluginsConfig{Enabled: true}
		d.Registry = registry
		d.Installer = plugininstall.New(plugininstall.Config{Store: st, Registry: registry})
	})
	cookie := f.login(t)
	if err := st.CreateInstalledPlugin(ctx, &store.InstalledPlugin{
		ID: "vmlogs", Name: "VictoriaLogs", Upstream: "http://192.0.2.10:9428",
		Cluster: "c1", Instance: "fleet-vmlogs", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	rec := f.request(t, http.MethodPut, "/api/v1/plugins/vmlogs/config",
		`{"config":{"storage.max_disk_gb":"20","storage.retention_days":"30"}}`, cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("storage apply = %d body=%s", rec.Code, rec.Body.String())
	}
	updates := srv.UpdateArgs()
	if len(updates) == 0 {
		t.Fatal("instance config was not updated")
	}
	got := updates[len(updates)-1].Instance.Config["oci.entrypoint"]
	want := "/victoria-logs-prod -retention.maxDiskSpaceUsageBytes=21474836480 -retentionPeriod=30d"
	if got != want {
		t.Fatalf("entrypoint = %q, want %q", got, want)
	}
	states := srv.UpdateStateArgs()
	if len(states) == 0 || states[len(states)-1].Action != "restart" {
		t.Fatalf("state actions = %#v", states)
	}

	rec = f.request(t, http.MethodPut, "/api/v1/plugins/vmlogs/config",
		`{"config":{"storage.max_disk_gb":"lots"}}`, cookie, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid storage value = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestStorageEntrypointComposition(t *testing.T) {
	if got := storageEntrypoint("/svc", "", 0, 0); got != "/svc" {
		t.Fatalf("empty = %q", got)
	}
	if got := storageEntrypoint("/svc", "/svc -retentionPeriod=7d --other", 10, 30); got !=
		"/svc --other -retention.maxDiskSpaceUsageBytes=10737418240 -retentionPeriod=30d" {
		t.Fatalf("replace = %q", got)
	}
	if maxDiskGB, retentionDays := parseStorageEntrypoint(
		"/svc -retention.maxDiskSpaceUsageBytes=21474836480 -retentionPeriod=30d"); maxDiskGB != 20 || retentionDays != 30 {
		t.Fatalf("parse = %d %d", maxDiskGB, retentionDays)
	}
	if got := storageEntrypoint("/svc", "-retentionPeriod=7d", 0, 0); got != "/svc" {
		t.Fatalf("flags only = %q", got)
	}
}
