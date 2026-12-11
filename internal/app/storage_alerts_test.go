package app

import (
	"context"
	"errors"
	"testing"

	"github.com/mickeyzzc/incus-fleet/internal/clusters"
	"github.com/mickeyzzc/incus-fleet/internal/config"
	"github.com/mickeyzzc/incus-fleet/internal/instances"
	"github.com/mickeyzzc/incus-fleet/internal/plugin"
)

type alertClusters struct{ items []clusters.Summary }

func (a alertClusters) List() []clusters.Summary { return a.items }

type alertResources struct {
	byCluster map[string]instances.Resources
	err       error
}

func (a alertResources) Resources(name string) (instances.Resources, error) {
	if a.err != nil {
		return instances.Resources{}, a.err
	}

	return a.byCluster[name], nil
}

func TestStorageAlertLevel(t *testing.T) {
	cases := []struct {
		used, total int64
		warn        int
		critical    int
		want        string
	}{
		{used: 0, total: 100, warn: 80, critical: 90, want: ""},
		{used: 79, total: 100, warn: 80, critical: 90, want: ""},
		{used: 80, total: 100, warn: 80, critical: 90, want: "warning"},
		{used: 89, total: 100, warn: 80, critical: 90, want: "warning"},
		{used: 90, total: 100, warn: 80, critical: 90, want: "critical"},
		{used: 100, total: 0, warn: 80, critical: 90, want: ""},
	}
	for _, tc := range cases {
		if got := storageAlertLevel(tc.used, tc.total, tc.warn, tc.critical); got != tc.want {
			t.Fatalf("storageAlertLevel(%d/%d) = %q, want %q", tc.used, tc.total, got, tc.want)
		}
	}
}

func TestCheckStorageAlertsTransitions(t *testing.T) {
	manager := alertClusters{items: []clusters.Summary{{Name: "c1"}}}
	resources := alertResources{byCluster: map[string]instances.Resources{
		"c1": {StoragePools: []instances.StoragePool{{Name: "default", Used: 85, Total: 100}}},
	}}
	thresholds := config.StorageConfig{WarnPercent: 80, CriticalPercent: 90}
	state := map[string]string{}
	registry := plugin.New()

	checkStorageAlerts(context.Background(), manager, resources, registry, thresholds, state, nil)
	if state["c1/default"] != "warning" {
		t.Fatalf("first level = %q", state["c1/default"])
	}

	resources.byCluster["c1"] = instances.Resources{StoragePools: []instances.StoragePool{{Name: "default", Used: 95, Total: 100}}}
	checkStorageAlerts(context.Background(), manager, resources, registry, thresholds, state, nil)
	if state["c1/default"] != "critical" {
		t.Fatalf("crossing level = %q", state["c1/default"])
	}

	resources.byCluster["c1"] = instances.Resources{StoragePools: []instances.StoragePool{{Name: "default", Used: 10, Total: 100}}}
	checkStorageAlerts(context.Background(), manager, resources, registry, thresholds, state, nil)
	if state["c1/default"] != "" {
		t.Fatalf("recovered level = %q", state["c1/default"])
	}

	// A failed read keeps the last level instead of pretending to recover.
	state["c1/default"] = "critical"
	resources.err = errors.New("offline")
	checkStorageAlerts(context.Background(), manager, resources, registry, thresholds, state, nil)
	if state["c1/default"] != "critical" {
		t.Fatalf("failed read changed level to %q", state["c1/default"])
	}
}

func TestWatchStorageAlertsStopsWithContext(_ *testing.T) {
	manager := alertClusters{items: []clusters.Summary{{Name: "c1"}}}
	resources := alertResources{byCluster: map[string]instances.Resources{
		"c1": {StoragePools: []instances.StoragePool{{Name: "default", Used: 95, Total: 100}}},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	watchStorageAlerts(ctx, manager, resources, nil, config.StorageConfig{WarnPercent: 80, CriticalPercent: 90}, nil)
}
