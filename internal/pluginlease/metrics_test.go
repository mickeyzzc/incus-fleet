package pluginlease

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func findAdmission(snapshot MetricsSnapshot, plugin, result, reason string) (AdmissionSnapshot, bool) {
	for _, entry := range snapshot.Admissions {
		if entry.Plugin == plugin && entry.Result == result && entry.Reason == reason {
			return entry, true
		}
	}

	return AdmissionSnapshot{}, false
}

func TestMetricsSnapshotRecordsAdmissions(t *testing.T) {
	svc, _, _ := newTestService(t, Config{MaxTTL: time.Hour})

	if _, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(context.Background(), "runner", Request{Image: "debian/13", TTLSeconds: 60}); err == nil {
		t.Fatal("expected invalid image rejection")
	}

	snapshot := svc.MetricsSnapshot()
	ok, found := findAdmission(snapshot, "runner", ResultOK, "")
	if !found || ok.Count != 1 {
		t.Fatalf("ok admission = %#v found=%v", ok, found)
	}
	if ok.Duration.Count != 1 || len(ok.Duration.Buckets) == 0 {
		t.Fatalf("ok duration = %#v", ok.Duration)
	}
	rejected, found := findAdmission(snapshot, "runner", ResultRejected, "invalid")
	if !found || rejected.Count != 1 || rejected.Duration.Count != 1 {
		t.Fatalf("invalid admission = %#v found=%v", rejected, found)
	}
}

func TestMetricsSnapshotRecordsQuotaAndCapabilityRejections(t *testing.T) {
	svc, _, _ := newTestService(t, Config{MaxTTL: time.Hour})
	manifests := svc.manifests.(*fakeManifests)
	capability := testCapability()
	capability.MaxConcurrent = 1
	manifests.items["runner"] = testManifest("runner", capability)

	if _, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60}); err == nil {
		t.Fatal("expected quota rejection")
	}
	if _, err := svc.Create(context.Background(), "plain", Request{Image: "runner-amd64", TTLSeconds: 60}); err == nil {
		t.Fatal("expected capability rejection")
	}

	snapshot := svc.MetricsSnapshot()
	if entry, ok := findAdmission(snapshot, "runner", ResultRejected, "quota"); !ok || entry.Count != 1 {
		t.Fatalf("quota admission = %#v ok=%v", entry, ok)
	}
	if entry, ok := findAdmission(snapshot, "plain", ResultRejected, "capability"); !ok || entry.Count != 1 {
		t.Fatalf("capability admission = %#v ok=%v", entry, ok)
	}
}

func TestMetricsSnapshotRecordsReapDelay(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	current := now
	svc, _, ops := newTestService(t, Config{MaxTTL: time.Hour, Clock: func() time.Time { return current }})
	lease, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	current = now.Add(3 * time.Minute)
	if _, err := svc.Reap(context.Background()); err != nil {
		t.Fatal(err)
	}

	snapshot := svc.MetricsSnapshot()
	var ok ReapSnapshot
	for _, entry := range snapshot.Reaps {
		if entry.Plugin == "runner" && entry.Result == ResultOK {
			ok = entry
		}
	}
	if ok.Count != 1 {
		t.Fatalf("reap = %#v", snapshot.Reaps)
	}
	// The lease expired at T+60s and was reaped at T+180s: 120s late.
	if ok.Delay.Sum < 119.9 || ok.Delay.Sum > 120.1 {
		t.Fatalf("delay sum = %f", ok.Delay.Sum)
	}

	ops.deleteErr = nil
	second, err := svc.Create(context.Background(), "runner", Request{Image: "runner-amd64", TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	_ = second
	ops.deleteErr = errReap
	current = current.Add(5 * time.Minute)
	if _, err := svc.Reap(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot = svc.MetricsSnapshot()
	failed := false
	for _, entry := range snapshot.Reaps {
		if entry.Plugin == "runner" && entry.Result == "error" {
			failed = entry.Count == 1
		}
	}
	if !failed {
		t.Fatalf("reap errors = %#v (lease %s)", snapshot.Reaps, lease.ID)
	}
}

func TestMetricsSnapshotJSONHandlesInfinity(t *testing.T) {
	snapshot := MetricsSnapshot{Admissions: []AdmissionSnapshot{{
		Plugin: "runner", Result: "ok", Count: 1,
		Duration: HistogramSnapshot{
			Buckets: []BucketSnapshot{{LE: 1, Count: 1}, {LE: math.Inf(1), Count: 1}},
			Sum:     0.5, Count: 1,
		},
	}}}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if !strings.Contains(string(raw), `"le":"+Inf"`) {
		t.Fatalf("json = %s", raw)
	}
	var roundTrip MetricsSnapshot
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	last := roundTrip.Admissions[0].Duration.Buckets[1]
	if !math.IsInf(last.LE, 1) || last.Count != 1 {
		t.Fatalf("round-trip bucket = %#v", last)
	}
}

func TestMetricsSnapshotFiltersByPlugin(t *testing.T) {
	snapshot := MetricsSnapshot{
		Admissions: []AdmissionSnapshot{
			{Plugin: "runner", Result: "ok", Count: 1},
			{Plugin: "scanner", Result: "ok", Count: 2},
		},
		Reaps: []ReapSnapshot{
			{Plugin: "runner", Result: "ok", Count: 3},
			{Plugin: "scanner", Result: "ok", Count: 4},
		},
	}
	filtered := snapshot.ForPlugin("scanner")
	if len(filtered.Admissions) != 1 || filtered.Admissions[0].Count != 2 {
		t.Fatalf("admissions = %#v", filtered.Admissions)
	}
	if len(filtered.Reaps) != 1 || filtered.Reaps[0].Count != 4 {
		t.Fatalf("reaps = %#v", filtered.Reaps)
	}
	if empty := snapshot.ForPlugin("missing"); len(empty.Admissions) != 0 || len(empty.Reaps) != 0 {
		t.Fatalf("missing = %#v", empty)
	}
}

func TestHistogramSnapshotIsCumulative(t *testing.T) {
	h := newHistogram([]float64{1, 5})
	for _, value := range []float64{0.5, 5, 10} {
		h.observe(value)
	}
	snapshot := h.snapshot()
	if snapshot.Count != 3 || math.Abs(snapshot.Sum-15.5) > 1e-9 {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	if snapshot.Buckets[0].Count != 1 || snapshot.Buckets[1].Count != 2 {
		t.Fatalf("buckets = %#v", snapshot.Buckets)
	}
	last := snapshot.Buckets[len(snapshot.Buckets)-1]
	if !math.IsInf(last.LE, 1) || last.Count != 3 {
		t.Fatalf("inf bucket = %#v", last)
	}
}
