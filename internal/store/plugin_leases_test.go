package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func testLease(id, pluginID string, cpu, memoryMB int, state string) *PluginLease {
	now := time.Now().UTC()
	return &PluginLease{
		ID: id, PluginID: pluginID, Cluster: "c1", Instance: "job-" + id,
		Image: "runner-amd64", CPU: cpu, MemoryMB: memoryMB, TTLSeconds: 60,
		State: state, CreatedAt: now, ExpiresAt: now.Add(time.Minute),
	}
}

func TestPluginLeaseQuotaAndUsage(t *testing.T) {
	s := openSQLite(t)
	ctx := context.Background()

	if err := s.CreatePluginLeaseWithQuota(ctx, testLease("a", "runner", 2, 2048, PluginLeaseProvisioning),
		LeaseLimits{MaxConcurrent: 2, MaxCPU: 4, MaxMemoryMB: 4096}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreatePluginLeaseWithQuota(ctx, testLease("b", "runner", 2, 2048, PluginLeaseRunning),
		LeaseLimits{MaxConcurrent: 2, MaxCPU: 4, MaxMemoryMB: 4096}); err != nil {
		t.Fatal(err)
	}
	active, cpu, memory, err := s.LeaseUsage(ctx, "runner")
	if err != nil || active != 2 || cpu != 4 || memory != 4096 {
		t.Fatalf("usage = %d/%d/%d err=%v", active, cpu, memory, err)
	}

	err = s.CreatePluginLeaseWithQuota(ctx, testLease("c", "runner", 1, 512, PluginLeaseProvisioning),
		LeaseLimits{MaxConcurrent: 2, MaxCPU: 4, MaxMemoryMB: 4096})
	if !errors.Is(err, ErrLeaseQuota) {
		t.Fatalf("third lease error = %v", err)
	}

	// Releasing a lease returns its budget: the count and sums ignore it.
	if err := s.UpdatePluginLeaseState(ctx, "a", PluginLeaseReleased, "", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	active, cpu, memory, err = s.LeaseUsage(ctx, "runner")
	if err != nil || active != 1 || cpu != 2 || memory != 2048 {
		t.Fatalf("usage after release = %d/%d/%d err=%v", active, cpu, memory, err)
	}
}

func TestPluginLeaseConcurrencyQuota(t *testing.T) {
	s := openSQLite(t)
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		if err := s.CreatePluginLeaseWithQuota(ctx, testLease(id, "runner", 1, 512, PluginLeaseProvisioning),
			LeaseLimits{MaxConcurrent: 2}); err != nil {
			t.Fatal(err)
		}
	}
	err := s.CreatePluginLeaseWithQuota(ctx, testLease("c", "runner", 1, 512, PluginLeaseProvisioning),
		LeaseLimits{MaxConcurrent: 2})
	if !errors.Is(err, ErrLeaseQuota) {
		t.Fatalf("error = %v", err)
	}
}

func TestPluginLeaseIdempotencyKeyIsUnique(t *testing.T) {
	s := openSQLite(t)
	ctx := context.Background()
	first := testLease("a", "runner", 1, 512, PluginLeaseProvisioning)
	first.IdempotencyKey = "job:1"
	if err := s.CreatePluginLeaseWithQuota(ctx, first, LeaseLimits{}); err != nil {
		t.Fatal(err)
	}
	second := testLease("b", "runner", 1, 512, PluginLeaseProvisioning)
	second.IdempotencyKey = "job:1"
	if err := s.CreatePluginLeaseWithQuota(ctx, second, LeaseLimits{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate key error = %v", err)
	}

	found, err := s.GetPluginLeaseByIdempotencyKey(ctx, "runner", "job:1")
	if err != nil || found.ID != "a" {
		t.Fatalf("found = %#v err=%v", found, err)
	}
	if _, err := s.GetPluginLeaseByIdempotencyKey(ctx, "runner", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty key error = %v", err)
	}
}

func TestPluginLeaseExpiryAndStates(t *testing.T) {
	s := openSQLite(t)
	ctx := context.Background()
	now := time.Now().UTC()

	expired := testLease("a", "runner", 1, 512, PluginLeaseRunning)
	expired.ExpiresAt = now.Add(-time.Minute)
	if err := s.CreatePluginLeaseWithQuota(ctx, expired, LeaseLimits{}); err != nil {
		t.Fatal(err)
	}
	future := testLease("b", "runner", 1, 512, PluginLeaseRunning)
	if err := s.CreatePluginLeaseWithQuota(ctx, future, LeaseLimits{}); err != nil {
		t.Fatal(err)
	}

	due, err := s.ListExpiredPluginLeases(ctx, now, 10)
	if err != nil || len(due) != 1 || due[0].ID != "a" {
		t.Fatalf("expired = %#v err=%v", due, err)
	}
	if err := s.UpdatePluginLeaseState(ctx, "a", PluginLeaseExpired, "ttl expired", now); err != nil {
		t.Fatal(err)
	}
	active, err := s.ListActivePluginLeases(ctx)
	if err != nil || len(active) != 1 || active[0].ID != "b" {
		t.Fatalf("active = %#v err=%v", active, err)
	}
	all, err := s.ListAllPluginLeases(ctx, true, 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("all = %#v err=%v", all, err)
	}
	if all[0].Annotations != nil {
		t.Fatalf("annotations = %#v", all[0].Annotations)
	}
	if _, err := s.GetPluginLease(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing lease error = %v", err)
	}
	if err := s.UpdatePluginLeaseState(ctx, "missing", PluginLeaseReleased, "", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing update error = %v", err)
	}
}

func TestPluginLeaseAnnotationsRoundTrip(t *testing.T) {
	s := openSQLite(t)
	ctx := context.Background()
	lease := testLease("a", "runner", 1, 512, PluginLeaseProvisioning)
	lease.Annotations = map[string]string{"job": "42", "repo": "scout"}
	if err := s.CreatePluginLeaseWithQuota(ctx, lease, LeaseLimits{}); err != nil {
		t.Fatal(err)
	}
	stored, err := s.GetPluginLease(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Annotations["job"] != "42" || stored.Annotations["repo"] != "scout" {
		t.Fatalf("annotations = %#v", stored.Annotations)
	}
}
