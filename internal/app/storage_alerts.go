package app

import (
	"context"
	"log/slog"
	"math"
	"time"

	"github.com/mickeyzzc/incus-fleet/internal/clusters"
	"github.com/mickeyzzc/incus-fleet/internal/config"
	"github.com/mickeyzzc/incus-fleet/internal/instances"
	"github.com/mickeyzzc/incus-fleet/internal/plugin"
)

// storageAlertInterval is how often every cluster's pools are re-read. Pool
// usage changes slowly, so five minutes is enough to give the operator time to
// act without hammering every member.
const storageAlertInterval = 5 * time.Minute

// storageAlertClusters is the cluster listing the watcher needs.
type storageAlertClusters interface {
	List() []clusters.Summary
}

// storageAlertResources lists pools with their current usage.
type storageAlertResources interface {
	Resources(clusterName string) (instances.Resources, error)
}

// watchStorageAlerts publishes one event when a pool crosses the warning or
// critical level and one when it recovers. The level is remembered per
// cluster/pool so a steady 91% pool does not spam the notification sink.
func watchStorageAlerts(
	ctx context.Context,
	manager storageAlertClusters,
	resources storageAlertResources,
	registry *plugin.Registry,
	thresholds config.StorageConfig,
	logger *slog.Logger,
) {
	if manager == nil || resources == nil {
		return
	}
	state := make(map[string]string)
	checkStorageAlerts(ctx, manager, resources, registry, thresholds, state, logger)

	ticker := time.NewTicker(storageAlertInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			checkStorageAlerts(ctx, manager, resources, registry, thresholds, state, logger)
		}
	}
}

// checkStorageAlerts evaluates every pool once and updates the level cache.
func checkStorageAlerts(
	ctx context.Context,
	manager storageAlertClusters,
	resources storageAlertResources,
	registry *plugin.Registry,
	thresholds config.StorageConfig,
	state map[string]string,
	logger *slog.Logger,
) {
	for _, cluster := range manager.List() {
		current, err := resources.Resources(cluster.Name)
		if err != nil {
			// A temporarily unreachable cluster must not look like a recovery.
			if logger != nil {
				logger.Debug("storage alert check skipped", "cluster", cluster.Name, "error", err)
			}
			continue
		}
		for _, pool := range current.StoragePools {
			level := storageAlertLevel(pool.Used, pool.Total, thresholds.WarnPercent, thresholds.CriticalPercent)
			key := cluster.Name + "/" + pool.Name
			previous := state[key]
			if previous == level {
				continue
			}
			state[key] = level
			if previous == "" && level == "" {
				continue
			}
			percent := storagePercent(pool.Used, pool.Total)
			if level == "" && logger != nil {
				logger.Info("storage usage recovered", "cluster", cluster.Name, "pool", pool.Name,
					"percent", percent)
			} else if logger != nil {
				logger.Warn("storage usage threshold crossed", "cluster", cluster.Name, "pool", pool.Name,
					"level", level, "percent", percent)
			}
			if registry == nil {
				continue
			}
			registry.Publish(ctx, plugin.Event{
				Type:    plugin.EventStorageThreshold,
				Subject: key,
				Payload: map[string]any{
					"cluster":          cluster.Name,
					"pool":             pool.Name,
					"used":             pool.Used,
					"total":            pool.Total,
					"percent":          percent,
					"level":            level,
					"warn_percent":     thresholds.WarnPercent,
					"critical_percent": thresholds.CriticalPercent,
				},
			})
		}
	}
}

// storageAlertLevel maps a usage ratio to the empty, warning or critical level.
func storageAlertLevel(used, total int64, warnPercent, criticalPercent int) string {
	if total == 0 {
		return ""
	}
	percent := float64(used) / float64(total) * 100
	switch {
	case percent >= float64(criticalPercent):
		return "critical"
	case percent >= float64(warnPercent):
		return "warning"
	default:
		return ""
	}
}

// storagePercent rounds the usage to one decimal for events and logs.
func storagePercent(used, total int64) float64 {
	if total == 0 {
		return 0
	}

	return math.Round(float64(used)/float64(total)*1000) / 10
}
