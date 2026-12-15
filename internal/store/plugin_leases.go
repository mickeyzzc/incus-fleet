package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Plugin lease states. A lease is provisioning until its instance starts, then
// running until the plugin releases it or fleet reaps it.
const (
	PluginLeaseProvisioning = "provisioning"
	PluginLeaseRunning      = "running"
	PluginLeaseReleased     = "released"
	PluginLeaseExpired      = "expired"
	PluginLeaseFailed       = "failed"
)

// ErrLeaseQuota marks an admission that would exceed the plugin's lease budget.
// The HTTP layer maps it to 429 so a well-behaved plugin backs off instead of
// retrying in a tight loop.
var ErrLeaseQuota = errors.New("store: plugin lease quota exceeded")

// PluginLease is one disposable instance a plugin borrowed from fleet. Fleet
// stores ownership, the granted size and the expiry so a plugin crash cannot
// leave an unaccounted worker behind.
type PluginLease struct {
	ID             string            `json:"id"`
	PluginID       string            `json:"plugin_id"`
	Purpose        string            `json:"purpose,omitempty"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
	Cluster        string            `json:"cluster"`
	Instance       string            `json:"instance"`
	Image          string            `json:"image"`
	CPU            int               `json:"cpu"`
	MemoryMB       int               `json:"memory_mb"`
	TTLSeconds     int               `json:"ttl_seconds"`
	State          string            `json:"state"`
	Detail         string            `json:"detail,omitempty"`
	Annotations    map[string]string `json:"annotations,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	ExpiresAt      time.Time         `json:"expires_at"`
	ReleasedAt     time.Time         `json:"released_at,omitempty"`
}

// LeaseLimits is the ceiling admission checks against. A zero value disables
// that dimension, so a plugin may cap concurrency without capping size.
type LeaseLimits struct {
	MaxConcurrent int
	MaxCPU        int
	MaxMemoryMB   int
}

// CreatePluginLeaseWithQuota admits a lease and inserts it in one transaction:
// concurrent requests can never overshoot the budget between a check and an
// insert.
func (s *SQLStore) CreatePluginLeaseWithQuota(ctx context.Context, lease *PluginLease, limits LeaseLimits) error {
	if lease == nil || lease.ID == "" || lease.PluginID == "" {
		return errors.New("store: plugin lease requires id and plugin id")
	}
	if lease.CreatedAt.IsZero() {
		lease.CreatedAt = time.Now().UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin plugin lease: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if limits.MaxConcurrent > 0 || limits.MaxCPU > 0 || limits.MaxMemoryMB > 0 {
		const usage = `SELECT COUNT(*), COALESCE(SUM(cpu), 0), COALESCE(SUM(memory_mb), 0)
			FROM plugin_leases WHERE plugin_id = ? AND state IN (?, ?)`
		var (
			active int
			cpu    int
			memory int
		)
		if err := tx.QueryRowContext(ctx, s.rebind(usage), lease.PluginID,
			PluginLeaseProvisioning, PluginLeaseRunning).Scan(&active, &cpu, &memory); err != nil {
			return fmt.Errorf("store: plugin lease usage: %w", err)
		}
		if limits.MaxConcurrent > 0 && active >= limits.MaxConcurrent {
			return fmt.Errorf("%w: %d of %d leases in use", ErrLeaseQuota, active, limits.MaxConcurrent)
		}
		if limits.MaxCPU > 0 && cpu+lease.CPU > limits.MaxCPU {
			return fmt.Errorf("%w: %d of %d vCPU in use", ErrLeaseQuota, cpu+lease.CPU, limits.MaxCPU)
		}
		if limits.MaxMemoryMB > 0 && memory+lease.MemoryMB > limits.MaxMemoryMB {
			return fmt.Errorf("%w: %d of %d MiB in use", ErrLeaseQuota, memory+lease.MemoryMB, limits.MaxMemoryMB)
		}
	}

	const query = `INSERT INTO plugin_leases
		(id, plugin_id, purpose, idempotency_key, cluster, instance, image, cpu, memory_mb,
		 ttl_seconds, state, detail, annotations, created_at, expires_at, released_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	_, err = tx.ExecContext(ctx, s.rebind(query),
		lease.ID, lease.PluginID, lease.Purpose, lease.IdempotencyKey, lease.Cluster,
		lease.Instance, lease.Image, lease.CPU, lease.MemoryMB, lease.TTLSeconds,
		lease.State, lease.Detail, encodeLeaseAnnotations(lease.Annotations),
		lease.CreatedAt.UnixNano(), lease.ExpiresAt.UnixNano(), int64(0))
	if err != nil {
		if isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("store: create plugin lease: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit plugin lease: %w", err)
	}

	return nil
}

// GetPluginLease loads one lease by id.
func (s *SQLStore) GetPluginLease(ctx context.Context, id string) (*PluginLease, error) {
	const query = `SELECT id, plugin_id, purpose, idempotency_key, cluster, instance, image,
		cpu, memory_mb, ttl_seconds, state, detail, annotations, created_at, expires_at, released_at
		FROM plugin_leases WHERE id = ?`
	lease, err := scanPluginLease(s.db.QueryRowContext(ctx, s.rebind(query), id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get plugin lease: %w", err)
	}

	return lease, nil
}

// GetPluginLeaseByIdempotencyKey resolves a repeated create request to the
// lease it already produced. An empty key never matches.
func (s *SQLStore) GetPluginLeaseByIdempotencyKey(ctx context.Context, pluginID, key string) (*PluginLease, error) {
	if strings.TrimSpace(key) == "" {
		return nil, ErrNotFound
	}
	const query = `SELECT id, plugin_id, purpose, idempotency_key, cluster, instance, image,
		cpu, memory_mb, ttl_seconds, state, detail, annotations, created_at, expires_at, released_at
		FROM plugin_leases WHERE plugin_id = ? AND idempotency_key = ?`
	lease, err := scanPluginLease(s.db.QueryRowContext(ctx, s.rebind(query), pluginID, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get plugin lease by key: %w", err)
	}

	return lease, nil
}

// ListPluginLeases returns one plugin's leases, newest first.
func (s *SQLStore) ListPluginLeases(ctx context.Context, pluginID string, includeReleased bool, limit int) ([]*PluginLease, error) {
	return s.listPluginLeases(ctx, pluginID, includeReleased, limit)
}

// ListAllPluginLeases returns every plugin's leases, newest first. Operators
// use it to see and reclaim orphaned workers.
func (s *SQLStore) ListAllPluginLeases(ctx context.Context, includeReleased bool, limit int) ([]*PluginLease, error) {
	return s.listPluginLeases(ctx, "", includeReleased, limit)
}

func (s *SQLStore) listPluginLeases(ctx context.Context, pluginID string, includeReleased bool, limit int) ([]*PluginLease, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	query := `SELECT id, plugin_id, purpose, idempotency_key, cluster, instance, image,
		cpu, memory_mb, ttl_seconds, state, detail, annotations, created_at, expires_at, released_at
		FROM plugin_leases`
	clauses := make([]string, 0, 2)
	args := make([]any, 0, 4)
	if pluginID != "" {
		clauses = append(clauses, "plugin_id = ?")
		args = append(args, pluginID)
	}
	if !includeReleased {
		clauses = append(clauses, "state IN (?, ?)")
		args = append(args, PluginLeaseProvisioning, PluginLeaseRunning)
	}
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, s.rebind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list plugin leases: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]*PluginLease, 0)
	for rows.Next() {
		lease, err := scanPluginLease(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan plugin lease: %w", err)
		}
		out = append(out, lease)
	}

	return out, rows.Err()
}

// ListActivePluginLeases returns every lease that still owns an instance.
func (s *SQLStore) ListActivePluginLeases(ctx context.Context) ([]*PluginLease, error) {
	return s.listPluginLeases(ctx, "", false, 500)
}

// ListExpiredPluginLeases returns active leases whose deadline passed. The
// reaper uses it; a zero limit scans the default page size.
func (s *SQLStore) ListExpiredPluginLeases(ctx context.Context, now time.Time, limit int) ([]*PluginLease, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	const query = `SELECT id, plugin_id, purpose, idempotency_key, cluster, instance, image,
		cpu, memory_mb, ttl_seconds, state, detail, annotations, created_at, expires_at, released_at
		FROM plugin_leases
		WHERE state IN (?, ?) AND expires_at <= ?
		ORDER BY expires_at ASC LIMIT ?`
	rows, err := s.db.QueryContext(ctx, s.rebind(query),
		PluginLeaseProvisioning, PluginLeaseRunning, now.UnixNano(), limit)
	if err != nil {
		return nil, fmt.Errorf("store: list expired plugin leases: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]*PluginLease, 0)
	for rows.Next() {
		lease, err := scanPluginLease(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan expired plugin lease: %w", err)
		}
		out = append(out, lease)
	}

	return out, rows.Err()
}

// UpdatePluginLeaseState moves a lease along its state machine. released_at is
// stamped once, when the lease stops owning an instance.
func (s *SQLStore) UpdatePluginLeaseState(ctx context.Context, id, state, detail string, releasedAt time.Time) error {
	query := `UPDATE plugin_leases SET state = ?, detail = ?`
	args := []any{state, detail}
	if !releasedAt.IsZero() {
		query += ", released_at = ?"
		args = append(args, releasedAt.UnixNano())
	}
	query += " WHERE id = ?"
	args = append(args, id)

	result, err := s.db.ExecContext(ctx, s.rebind(query), args...)
	if err != nil {
		return fmt.Errorf("store: update plugin lease: %w", err)
	}
	if n, err := result.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}

	return nil
}

// RequeuePluginLease resets a finished lease for another provisioning attempt:
// a job retried after its earlier worker was released or failed keeps its
// idempotency row and name instead of minting a second record.
func (s *SQLStore) RequeuePluginLease(ctx context.Context, id string, expiresAt, now time.Time) error {
	const query = `UPDATE plugin_leases
		SET state = ?, detail = '', created_at = ?, expires_at = ?, released_at = 0
		WHERE id = ?`
	result, err := s.db.ExecContext(ctx, s.rebind(query),
		PluginLeaseProvisioning, now.UnixNano(), expiresAt.UnixNano(), id)
	if err != nil {
		return fmt.Errorf("store: requeue plugin lease: %w", err)
	}
	if n, err := result.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}

	return nil
}

// LeaseUsage reports the budget a plugin currently consumes. The manifest
// provides the ceiling; the store only counts.
func (s *SQLStore) LeaseUsage(ctx context.Context, pluginID string) (active, cpu, memoryMB int, err error) {
	const query = `SELECT COUNT(*), COALESCE(SUM(cpu), 0), COALESCE(SUM(memory_mb), 0)
		FROM plugin_leases WHERE plugin_id = ? AND state IN (?, ?)`
	if err := s.db.QueryRowContext(ctx, s.rebind(query), pluginID,
		PluginLeaseProvisioning, PluginLeaseRunning).Scan(&active, &cpu, &memoryMB); err != nil {
		return 0, 0, 0, fmt.Errorf("store: plugin lease usage: %w", err)
	}

	return active, cpu, memoryMB, nil
}

type leaseScanner interface {
	Scan(dest ...any) error
}

func scanPluginLease(row leaseScanner) (*PluginLease, error) {
	var (
		lease     PluginLease
		created   int64
		expires   int64
		released  int64
		annotated string
	)
	if err := row.Scan(&lease.ID, &lease.PluginID, &lease.Purpose, &lease.IdempotencyKey,
		&lease.Cluster, &lease.Instance, &lease.Image, &lease.CPU, &lease.MemoryMB,
		&lease.TTLSeconds, &lease.State, &lease.Detail, &annotated, &created, &expires, &released); err != nil {
		return nil, err
	}
	lease.CreatedAt = time.Unix(0, created).UTC()
	lease.ExpiresAt = time.Unix(0, expires).UTC()
	if released > 0 {
		lease.ReleasedAt = time.Unix(0, released).UTC()
	}
	lease.Annotations = decodeLeaseAnnotations(annotated)

	return &lease, nil
}
