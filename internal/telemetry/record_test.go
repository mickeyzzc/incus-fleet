package telemetry

import (
	"testing"
	"time"
)

func TestRecordStoresAndForwards(t *testing.T) {
	store := New(10)
	forwarded := make([]Series, 0)
	store.SetSink(func(series []Series) { forwarded = append(forwarded, series...) })

	now := time.Now().UTC()
	added := store.Record([]Series{
		{Name: "fleet_plugin_lease_active", Labels: map[string]string{"plugin": "runner"},
			Points: []Sample{{At: now, Value: 2}}},
		{Name: "fleet_plugin_lease_admissions_total", Type: "counter",
			Labels: map[string]string{"plugin": "runner", "result": "ok"},
			Points: []Sample{{At: now, Value: 5}}},
	})
	if added != 2 {
		t.Fatalf("added = %d", added)
	}
	if len(forwarded) != 2 {
		t.Fatalf("forwarded = %#v", forwarded)
	}
	if forwarded[0].Labels["plugin"] != "runner" || forwarded[0].Type != "gauge" {
		t.Fatalf("gauge series = %#v", forwarded[0])
	}
	if forwarded[1].Type != "counter" {
		t.Fatalf("counter series = %#v", forwarded[1])
	}

	active := store.Query(Filter{Metric: "fleet_plugin_lease_active"})
	if len(active) != 1 || len(active[0].Points) != 1 || active[0].Points[0].Value != 2 {
		t.Fatalf("query = %#v", active)
	}
}

func TestRecordRejectsInvalidAndStale(t *testing.T) {
	store := New(10)
	now := time.Now().UTC()
	added := store.Record([]Series{
		{Name: "other_metric", Points: []Sample{{At: now, Value: 1}}},
		{Name: "fleet_plugin_lease_active"},
		{Name: "fleet_plugin_lease_active", Points: []Sample{{At: now.Add(-2 * Retention), Value: 1}}},
		{Name: "fleet_plugin_lease_active", Points: []Sample{{At: now.Add(10 * time.Minute), Value: 1}}},
	})
	if added != 0 {
		t.Fatalf("added = %d", added)
	}
	if store.Len() != 0 {
		t.Fatalf("store length = %d", store.Len())
	}
}

func TestRecordRespectsMaxSeries(t *testing.T) {
	store := New(1)
	now := time.Now().UTC()
	if added := store.Record([]Series{
		{Name: "fleet_plugin_lease_active", Labels: map[string]string{"plugin": "a"},
			Points: []Sample{{At: now, Value: 1}}},
	}); added != 1 {
		t.Fatalf("first added = %d", added)
	}
	if added := store.Record([]Series{
		{Name: "fleet_plugin_lease_active", Labels: map[string]string{"plugin": "b"},
			Points: []Sample{{At: now, Value: 1}}},
	}); added != 0 {
		t.Fatalf("second added = %d", added)
	}
	if store.Len() != 1 {
		t.Fatalf("store length = %d", store.Len())
	}
}
