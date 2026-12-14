package leasemetrics

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/mickeyzzc/incus-fleet/internal/pluginlease"
	"github.com/mickeyzzc/incus-fleet/internal/telemetry"
)

type fakeLeaseMetrics struct {
	usage    map[string]pluginlease.Usage
	failing  map[string]bool
	snapshot pluginlease.MetricsSnapshot
}

func (f *fakeLeaseMetrics) Usage(_ context.Context, pluginID string) (pluginlease.Usage, error) {
	if f.failing[pluginID] {
		return pluginlease.Usage{}, errors.New("lease store unavailable")
	}

	return f.usage[pluginID], nil
}

func (f *fakeLeaseMetrics) MetricsSnapshot() pluginlease.MetricsSnapshot { return f.snapshot }

func findLeaseSeries(series []telemetry.Series, name string, labels map[string]string) *telemetry.Series {
	for i := range series {
		if series[i].Name != name {
			continue
		}
		matches := true
		for key, value := range labels {
			if series[i].Labels[key] != value {
				matches = false
				break
			}
		}
		if matches {
			return &series[i]
		}
	}

	return nil
}

func TestSeriesExportsGaugesAndHistograms(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	source := &fakeLeaseMetrics{
		usage: map[string]pluginlease.Usage{
			"runner": {
				Enabled: true, Active: 2, MaxConcurrent: 4,
				CPU: 4, MaxCPU: 16, MemoryMB: 2048, MaxMemoryMB: 8192,
			},
		},
		failing: map[string]bool{"broken": true},
		snapshot: pluginlease.MetricsSnapshot{
			Admissions: []pluginlease.AdmissionSnapshot{{
				Plugin: "runner", Result: "ok", Count: 3,
				Duration: pluginlease.HistogramSnapshot{
					Buckets: []pluginlease.BucketSnapshot{
						{LE: 1, Count: 2}, {LE: math.Inf(1), Count: 3},
					},
					Sum: 0.75, Count: 3,
				},
			}, {
				Plugin: "runner", Result: "rejected", Reason: "quota", Count: 1,
				Duration: pluginlease.HistogramSnapshot{
					Buckets: []pluginlease.BucketSnapshot{{LE: math.Inf(1), Count: 1}},
					Sum:     0.1, Count: 1,
				},
			}},
			Reaps: []pluginlease.ReapSnapshot{{
				Plugin: "runner", Result: "ok", Count: 1,
				Delay: pluginlease.HistogramSnapshot{
					Buckets: []pluginlease.BucketSnapshot{{LE: 60, Count: 1}, {LE: math.Inf(1), Count: 1}},
					Sum:     12, Count: 1,
				},
			}},
		},
	}

	series := Series(context.Background(), source, []string{"runner", "broken"}, now)
	if len(series) == 0 {
		t.Fatal("no series exported")
	}
	if got := findLeaseSeries(series, "fleet_plugin_lease_active", map[string]string{"plugin": "runner"}); got == nil || got.Points[0].Value != 2 {
		t.Fatalf("active gauge = %#v", got)
	}
	if got := findLeaseSeries(series, "fleet_plugin_lease_memory_bytes", map[string]string{"plugin": "runner"}); got == nil || got.Points[0].Value != 2048*1024*1024 {
		t.Fatalf("memory gauge = %#v", got)
	}
	if got := findLeaseSeries(series, "fleet_plugin_lease_concurrency_limit", map[string]string{"plugin": "runner"}); got == nil || got.Points[0].Value != 4 {
		t.Fatalf("limit gauge = %#v", got)
	}
	if got := findLeaseSeries(series, "fleet_plugin_lease_admissions_total", map[string]string{"plugin": "runner", "result": "ok"}); got == nil || got.Points[0].Value != 3 || got.Type != "counter" {
		t.Fatalf("admission counter = %#v", got)
	}
	if got := findLeaseSeries(series, "fleet_plugin_lease_admissions_total", map[string]string{"plugin": "runner", "result": "rejected", "reason": "quota"}); got == nil || got.Points[0].Value != 1 {
		t.Fatalf("quota counter = %#v", got)
	}
	if got := findLeaseSeries(series, "fleet_plugin_lease_admission_duration_seconds_bucket", map[string]string{"plugin": "runner", "result": "ok", "le": "1"}); got == nil || got.Points[0].Value != 2 {
		t.Fatalf("bucket le=1 = %#v", got)
	}
	if got := findLeaseSeries(series, "fleet_plugin_lease_admission_duration_seconds_bucket", map[string]string{"plugin": "runner", "result": "ok", "le": "+Inf"}); got == nil || got.Points[0].Value != 3 {
		t.Fatalf("bucket +Inf = %#v", got)
	}
	if got := findLeaseSeries(series, "fleet_plugin_lease_admission_duration_seconds_sum", map[string]string{"plugin": "runner", "result": "ok"}); got == nil || math.Abs(got.Points[0].Value-0.75) > 1e-9 {
		t.Fatalf("duration sum = %#v", got)
	}
	if got := findLeaseSeries(series, "fleet_plugin_lease_reaped_total", map[string]string{"plugin": "runner", "result": "ok"}); got == nil || got.Points[0].Value != 1 {
		t.Fatalf("reap counter = %#v", got)
	}
	if got := findLeaseSeries(series, "fleet_plugin_lease_reap_delay_seconds_sum", map[string]string{"plugin": "runner", "result": "ok"}); got == nil || got.Points[0].Value != 12 {
		t.Fatalf("reap delay = %#v", got)
	}
	if got := findLeaseSeries(series, "fleet_plugin_lease_active", map[string]string{"plugin": "broken"}); got != nil {
		t.Fatalf("failing plugin leaked a series: %#v", got)
	}
	for _, item := range series {
		if item.Points[0].At != now {
			t.Fatalf("sample timestamp = %s", item.Points[0].At)
		}
	}
}

func TestSeriesRecordIntoTelemetry(t *testing.T) {
	now := time.Now().UTC()
	store := telemetry.New(200)
	source := &fakeLeaseMetrics{usage: map[string]pluginlease.Usage{
		"runner": {Enabled: true, Active: 1, MaxConcurrent: 2, CPU: 2, MaxCPU: 4, MemoryMB: 1024},
	}}
	series := Series(context.Background(), source, []string{"runner"}, now)
	if len(series) == 0 {
		t.Fatal("no series")
	}
	if added := store.Record(series); added == 0 {
		t.Fatal("telemetry refused the lease series")
	}
	query := store.Query(telemetry.Filter{Metric: "fleet_plugin_lease_"})
	if len(query) != len(series) {
		t.Fatalf("stored series = %d, want %d", len(query), len(series))
	}
}

func TestRunEveryExportsOnInterval(t *testing.T) {
	store := telemetry.New(100)
	source := &fakeLeaseMetrics{usage: map[string]pluginlease.Usage{
		"runner": {Enabled: true, Active: 1, MaxConcurrent: 2, CPU: 1, MemoryMB: 512},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunEvery(ctx, source, []string{"runner"}, store, slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Millisecond)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for store.Len() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunEvery did not stop")
	}
	if store.Len() == 0 {
		t.Fatal("no series recorded")
	}
	if got := store.Query(telemetry.Filter{Metric: "fleet_plugin_lease_active"}); len(got) == 0 {
		t.Fatal("active gauge missing")
	}
}

func TestRunRefusesIncompleteConfiguration(t *testing.T) {
	Run(context.Background(), nil, []string{"runner"}, telemetry.New(10), slog.Default())
	Run(context.Background(), &fakeLeaseMetrics{}, []string{"runner"}, nil, slog.Default())
}

func TestSeriesSkipsWhenNoPlugins(t *testing.T) {
	if series := Series(context.Background(), &fakeLeaseMetrics{}, nil, time.Now()); len(series) != 0 {
		t.Fatalf("series = %#v", series)
	}
}
