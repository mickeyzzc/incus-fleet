package config

import "testing"

func TestPluginLeasesDefaults(t *testing.T) {
	cfg := minimalConfig()
	cfg.applyDefaults()

	if cfg.Plugins.Leases.Enabled {
		t.Fatal("plugin leases defaulted to enabled, want opt-in")
	}
	if cfg.Plugins.Leases.MaxTTL != defaultPluginLeaseMaxTTL {
		t.Errorf("MaxTTL = %q, want %q", cfg.Plugins.Leases.MaxTTL, defaultPluginLeaseMaxTTL)
	}
	if cfg.Plugins.Leases.ReapInterval != defaultPluginLeaseReapEvery {
		t.Errorf("ReapInterval = %q, want %q", cfg.Plugins.Leases.ReapInterval, defaultPluginLeaseReapEvery)
	}
	if cfg.Plugins.Leases.StoragePool != defaultPluginLeaseStoragePool {
		t.Errorf("StoragePool = %q, want %q", cfg.Plugins.Leases.StoragePool, defaultPluginLeaseStoragePool)
	}
}

func TestPluginLeasesValidation(t *testing.T) {
	cfg := minimalConfig()
	cfg.Plugins = PluginsConfig{Enabled: true, Leases: PluginLeasesConfig{Enabled: true}}
	cfg.applyDefaults()
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected plugins.leases.network error")
	}

	cfg = minimalConfig()
	cfg.Plugins = PluginsConfig{Enabled: true, Leases: PluginLeasesConfig{Enabled: true, Network: "incusbr0", MaxTTL: "soon"}}
	cfg.applyDefaults()
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected max_ttl duration error")
	}

	cfg = minimalConfig()
	cfg.Plugins = PluginsConfig{Enabled: true, Leases: PluginLeasesConfig{Enabled: true, Network: "incusbr0", MaxTTL: "1h", ReapInterval: "later"}}
	cfg.applyDefaults()
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected reap_interval duration error")
	}

	cfg = minimalConfig()
	cfg.Plugins = PluginsConfig{Enabled: true, Leases: PluginLeasesConfig{Enabled: true, Network: "incusbr0"}}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestPluginLeasesEnvOverrides(t *testing.T) {
	t.Setenv("INCUS_FLEET_PLUGINS_LEASES_ENABLED", "true")
	t.Setenv("INCUS_FLEET_PLUGINS_LEASES_NETWORK", "fleetbr0")
	t.Setenv("INCUS_FLEET_PLUGINS_LEASES_MAX_TTL", "45m")

	cfg := minimalConfig()
	cfg.applyEnv()
	if !cfg.Plugins.Leases.Enabled || cfg.Plugins.Leases.Network != "fleetbr0" || cfg.Plugins.Leases.MaxTTL != "45m" {
		t.Fatalf("leases = %#v", cfg.Plugins.Leases)
	}
}
