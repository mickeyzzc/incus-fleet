// Package leasemetrics exports plugin lease telemetry into the fleet ring buffer.
package leasemetrics

import (
	"context"
	"log/slog"
	"math"
	"strconv"
	"time"

	"github.com/mickeyzzc/incus-fleet/internal/pluginlease"
	"github.com/mickeyzzc/incus-fleet/internal/telemetry"
)

// DefaultInterval matches the inventory push: dashboards can join both.
const DefaultInterval = 30 * time.Second

// Source is the slice of the lease service the exporter needs. A narrow
// interface keeps the exporter testable without a database.
type Source interface {
	Usage(ctx context.Context, pluginID string) (pluginlease.Usage, error)
	MetricsSnapshot() pluginlease.MetricsSnapshot
}

// Run publishes lease gauges and counters into the telemetry ring, which
// forwards them to the configured remote-write target. It runs only when
// telemetry is enabled; the lease service itself never depends on metrics.
func Run(ctx context.Context, source Source, plugins []string,
	store *telemetry.Store, logger *slog.Logger) {
	RunEvery(ctx, source, plugins, store, logger, DefaultInterval)
}

// RunEvery is Run with an injectable interval so the exporter can be tested
// without waiting for the production scrape.
func RunEvery(ctx context.Context, source Source, plugins []string,
	store *telemetry.Store, logger *slog.Logger, interval time.Duration) {
	if source == nil || store == nil || len(plugins) == 0 {
		return
	}
	if interval <= 0 {
		interval = DefaultInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			series := Series(ctx, source, plugins, time.Now().UTC())
			if len(series) > 0 {
				store.Record(series)
			}
			logger.Debug("lease metrics exported", "series", len(series))
		}
	}
}

// Series renders one scrape in Prometheus exposition shape. The
// active/usage gauges come from the lease table; admissions and reap delays are
// process counters, so they survive until the fleet process restarts.
func Series(ctx context.Context, source Source, plugins []string, now time.Time) []telemetry.Series {
	series := make([]telemetry.Series, 0, len(plugins)*4)
	for _, pluginID := range plugins {
		usage, err := source.Usage(ctx, pluginID)
		if err != nil {
			continue
		}
		labels := map[string]string{"plugin": pluginID}
		series = append(series,
			newSeries("fleet_plugin_lease_active", labels, "gauge", float64(usage.Active), now),
			newSeries("fleet_plugin_lease_cpu_cores", labels, "gauge", float64(usage.CPU), now),
			newSeries("fleet_plugin_lease_memory_bytes", labels, "gauge",
				float64(usage.MemoryMB)*1024*1024, now),
			newSeries("fleet_plugin_lease_concurrency_limit", labels, "gauge",
				float64(usage.MaxConcurrent), now),
		)
	}

	snapshot := source.MetricsSnapshot()
	for _, admission := range snapshot.Admissions {
		labels := map[string]string{"plugin": admission.Plugin, "result": admission.Result}
		if admission.Reason != "" {
			labels["reason"] = admission.Reason
		}
		series = append(series, newSeries("fleet_plugin_lease_admissions_total", labels, "counter",
			float64(admission.Count), now))
		series = append(series, histogramSeries(
			"fleet_plugin_lease_admission_duration_seconds", labels, admission.Duration, now)...)
	}
	for _, reap := range snapshot.Reaps {
		labels := map[string]string{"plugin": reap.Plugin, "result": reap.Result}
		series = append(series, newSeries("fleet_plugin_lease_reaped_total", labels, "counter",
			float64(reap.Count), now))
		series = append(series, histogramSeries(
			"fleet_plugin_lease_reap_delay_seconds", labels, reap.Delay, now)...)
	}

	return series
}

func newSeries(name string, labels map[string]string, kind string, value float64, now time.Time) telemetry.Series {
	return telemetry.Series{
		Name: name, Labels: labels, Type: kind,
		Points: []telemetry.Sample{{At: now, Value: value}},
	}
}

// histogramSeries renders cumulative buckets plus _sum and _count, the
// Prometheus layout a histogram is queried through.
func histogramSeries(name string, labels map[string]string,
	histogram pluginlease.HistogramSnapshot, now time.Time) []telemetry.Series {
	out := make([]telemetry.Series, 0, len(histogram.Buckets)+2)
	for _, bucket := range histogram.Buckets {
		le := "+Inf"
		if !math.IsInf(bucket.LE, 1) {
			le = strconv.FormatFloat(bucket.LE, 'g', -1, 64)
		}
		bucketLabels := make(map[string]string, len(labels)+1)
		for key, value := range labels {
			bucketLabels[key] = value
		}
		bucketLabels["le"] = le
		out = append(out, newSeries(name+"_bucket", bucketLabels, "counter",
			float64(bucket.Count), now))
	}
	out = append(out,
		newSeries(name+"_sum", labels, "counter", histogram.Sum, now),
		newSeries(name+"_count", labels, "counter", float64(histogram.Count), now),
	)

	return out
}
