package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/mickeyzzc/incus-fleet/internal/pluginlease"
	"github.com/mickeyzzc/incus-fleet/internal/store"
)

// leaseView renders a lease with RFC 3339 timestamps and no zero-value noise.
type leaseView struct {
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
	CreatedAt      string            `json:"created_at"`
	ExpiresAt      string            `json:"expires_at"`
	ReleasedAt     string            `json:"released_at,omitempty"`
}

func toLeaseView(lease *store.PluginLease) leaseView {
	view := leaseView{
		ID: lease.ID, PluginID: lease.PluginID, Purpose: lease.Purpose,
		IdempotencyKey: lease.IdempotencyKey, Cluster: lease.Cluster,
		Instance: lease.Instance, Image: lease.Image, CPU: lease.CPU,
		MemoryMB: lease.MemoryMB, TTLSeconds: lease.TTLSeconds, State: lease.State,
		Detail: lease.Detail, Annotations: lease.Annotations,
		CreatedAt: lease.CreatedAt.Format(time.RFC3339),
		ExpiresAt: lease.ExpiresAt.Format(time.RFC3339),
	}
	if !lease.ReleasedAt.IsZero() {
		view.ReleasedAt = lease.ReleasedAt.Format(time.RFC3339)
	}

	return view
}

// createPluginLease admits a disposable worker for one plugin.
func (a *API) createPluginLease(w http.ResponseWriter, r *http.Request) {
	if a.leases == nil || !a.leases.Enabled() {
		writeError(w, http.StatusForbidden, "leases_disabled", "plugin instance leases are disabled")
		return
	}
	var req pluginlease.Request
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	lease, err := a.leases.Create(r.Context(), r.PathValue("id"), req)
	if err != nil {
		a.leaseError(w, r, err)
		return
	}

	writeJSON(w, http.StatusCreated, toLeaseView(lease))
}

// listPluginLeases returns a plugin's leases plus the budget it consumes.
func (a *API) listPluginLeases(w http.ResponseWriter, r *http.Request) {
	if a.leases == nil {
		writeError(w, http.StatusServiceUnavailable, "leases_unavailable", "plugin leases are not configured")
		return
	}
	pluginID := r.PathValue("id")
	leases, err := a.leases.List(r.Context(), pluginID, includeReleased(r))
	if err != nil {
		a.leaseError(w, r, err)
		return
	}
	usage, err := a.leases.Usage(r.Context(), pluginID)
	if err != nil {
		a.leaseError(w, r, err)
		return
	}

	views := make([]leaseView, 0, len(leases))
	for _, lease := range leases {
		views = append(views, toLeaseView(lease))
	}
	writeJSON(w, http.StatusOK, map[string]any{"leases": views, "usage": usage})
}

// getPluginLease returns one lease.
func (a *API) getPluginLease(w http.ResponseWriter, r *http.Request) {
	if a.leases == nil {
		writeError(w, http.StatusServiceUnavailable, "leases_unavailable", "plugin leases are not configured")
		return
	}
	lease, err := a.leases.Get(r.Context(), r.PathValue("id"), r.PathValue("lease"))
	if err != nil {
		a.leaseError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, toLeaseView(lease))
}

// releasePluginLease deletes one plugin-owned worker.
func (a *API) releasePluginLease(w http.ResponseWriter, r *http.Request) {
	if a.leases == nil {
		writeError(w, http.StatusServiceUnavailable, "leases_unavailable", "plugin leases are not configured")
		return
	}
	force := r.URL.Query().Get("force") == "1" || r.URL.Query().Get("force") == "true"
	if err := a.leases.Release(r.Context(), r.PathValue("id"), r.PathValue("lease"), force); err != nil {
		a.leaseError(w, r, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// listLeases returns every plugin's leases so an operator can see and reclaim
// orphaned workers.
func (a *API) listLeases(w http.ResponseWriter, r *http.Request) {
	if a.leases == nil {
		writeError(w, http.StatusServiceUnavailable, "leases_unavailable", "plugin leases are not configured")
		return
	}
	leases, err := a.leases.List(r.Context(), "", includeReleased(r))
	if err != nil {
		a.leaseError(w, r, err)
		return
	}
	views := make([]leaseView, 0, len(leases))
	for _, lease := range leases {
		views = append(views, toLeaseView(lease))
	}

	writeJSON(w, http.StatusOK, map[string]any{"leases": views})
}

// releaseLease is the operator override: it ignores plugin ownership.
func (a *API) releaseLease(w http.ResponseWriter, r *http.Request) {
	if a.leases == nil {
		writeError(w, http.StatusServiceUnavailable, "leases_unavailable", "plugin leases are not configured")
		return
	}
	force := r.URL.Query().Get("force") == "1" || r.URL.Query().Get("force") == "true"
	if err := a.leases.Release(r.Context(), "", r.PathValue("lease"), force); err != nil {
		a.leaseError(w, r, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func includeReleased(r *http.Request) bool {
	value := r.URL.Query().Get("include_released")
	if value == "" {
		return false
	}
	parsed, err := strconv.ParseBool(value)

	return err == nil && parsed
}

// leaseError maps service errors to stable API codes. A plugin keys retry
// behaviour off these, so they must not be collapsed into 500.
func (a *API) leaseError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, pluginlease.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, pluginlease.ErrCapabilityNotDeclared):
		writeError(w, http.StatusForbidden, "capability_not_declared", err.Error())
	case errors.Is(err, pluginlease.ErrNotInstalled):
		writeError(w, http.StatusConflict, "plugin_not_installed", err.Error())
	case errors.Is(err, pluginlease.ErrDisabled), errors.Is(err, pluginlease.ErrNetworkUnconfigured):
		writeError(w, http.StatusForbidden, "leases_disabled", err.Error())
	case errors.Is(err, store.ErrLeaseQuota):
		writeError(w, http.StatusTooManyRequests, "lease_quota_exceeded", err.Error())
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, "lease_conflict", err.Error())
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "lease not found")
	default:
		a.serviceError(w, r, err)
	}
}
