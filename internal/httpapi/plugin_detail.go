package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mickeyzzc/incus-fleet/internal/config"
	"github.com/mickeyzzc/incus-fleet/internal/instances"
	"github.com/mickeyzzc/incus-fleet/internal/plugin"
	"github.com/mickeyzzc/incus-fleet/internal/store"
)

type pluginConfigRequest struct {
	Config map[string]string `json:"config"`
}

// putPluginConfig saves operator-edited template values and re-injects them
// into a running instance when one was created by fleet. Keys must be declared
// by the plugin manifest and values must pass the manifest's type validation.
func (a *API) putPluginConfig(w http.ResponseWriter, r *http.Request) {
	if !a.requirePluginManager(w) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	p, ok := a.registry.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "plugin is not registered")
		return
	}
	var req pluginConfigRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if len(req.Config) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "at least one config value is required")
		return
	}

	manifest := p.Manifest()
	merged := make(map[string]string, len(manifest.Install.Templates))
	for _, template := range manifest.Install.Templates {
		merged[template.Name] = template.Default
	}
	// storage.* keys are fleet settings, not manifest templates: keep them out
	// of template validation but persist and apply them below.
	storageValues := map[string]string{}
	for key, value := range req.Config {
		key = strings.TrimSpace(key)
		if strings.HasPrefix(key, "storage.") {
			storageValues[key] = strings.TrimSpace(value)
			continue
		}
		merged[key] = strings.TrimSpace(value)
	}
	resolved, err := plugin.RenderTemplates(manifest, merged)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}
	var entry *store.InstalledPlugin
	if stored, err := a.store.GetInstalledPlugin(r.Context(), id); err == nil {
		entry = stored
	}

	// Storage limits change the OCI entrypoint and restart the service, so
	// apply them before persisting: a failed restart must not look saved.
	if len(storageValues) > 0 && entry != nil && entry.Cluster != "" && entry.Instance != "" && a.instances != nil {
		if err := a.applyStorageLimits(r.Context(), id, entry, storageValues); err != nil {
			a.serviceError(w, r, err)
			return
		}
	}

	for key, value := range req.Config {
		if err := a.store.UpsertPluginConfig(r.Context(), id, strings.TrimSpace(key), strings.TrimSpace(value)); err != nil {
			a.serviceError(w, r, err)
			return
		}
	}

	// Re-inject template values through the file API: OCI service images ship
	// no shell, so a script would fail silently.
	if entry != nil && entry.Cluster != "" && entry.Instance != "" && a.instances != nil {
		_ = a.instances.MkdirDir(entry.Cluster, entry.Instance, "/etc/fleet-plugin")
		if err := a.instances.UploadFile(entry.Cluster, entry.Instance, "/etc/fleet-plugin/config.env",
			[]byte(plugin.ConfigEnv(resolved))); err != nil {
			a.logger.Warn("plugin config upload failed", "plugin", id, "error", err)
		}
	}

	a.recordPluginActivity(r, id, "plugin.config.update", strings.Join(sortedKeys(req.Config), ","))
	view, ok := a.pluginViewByID(id)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "plugin not found")
		return
	}
	if err := a.decoratePluginView(r, &view); err != nil {
		a.serviceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// applyStorageLimits rewrites the OCI entrypoint with the requested cap and
// retention, then restarts the instance so the flags take effect.
func (a *API) applyStorageLimits(ctx context.Context, id string, entry *store.InstalledPlugin, values map[string]string) error {
	item, ok := a.findCatalogItem(id)
	if !ok || item.Entrypoint == "" {
		return fmt.Errorf("%w: storage limits are not supported for %s", instances.ErrInvalidRequest, id)
	}
	detail, err := a.instances.Get(entry.Cluster, entry.Instance)
	if err != nil {
		return err
	}
	current := strings.TrimSpace(detail.Config["oci.entrypoint"])
	currentMax, currentDays := parseStorageEntrypoint(current)
	maxDiskGB, err := storageValue(values, "storage.max_disk_gb", currentMax)
	if err != nil {
		return err
	}
	retentionDays, err := storageValue(values, "storage.retention_days", currentDays)
	if err != nil {
		return err
	}
	next := storageEntrypoint(item.Entrypoint, current, maxDiskGB, retentionDays)
	if next == current {
		return nil
	}
	if _, err := a.instances.SetConfig(ctx, entry.Cluster, entry.Instance, map[string]string{"oci.entrypoint": next}); err != nil {
		return err
	}
	if err := a.instances.Action(ctx, entry.Cluster, entry.Instance, instances.ActionRequest{Action: "restart"}); err != nil {
		return fmt.Errorf("restart %s to apply storage limits: %w", entry.Instance, err)
	}

	return nil
}

// storageValue parses one optional non-negative integer, keeping the current
// value when the key is absent.
func storageValue(values map[string]string, key string, current int) (int, error) {
	raw, ok := values[key]
	if !ok {
		return current, nil
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("%w: %s must be a non-negative integer", instances.ErrInvalidRequest, key)
	}

	return value, nil
}

// storageEntrypoint keeps the service command and unrelated flags, replaces
// the retention flags, and appends the requested ones.
func storageEntrypoint(base, current string, maxDiskGB, retentionDays int) string {
	fields := strings.Fields(current)
	kept := make([]string, 0, len(fields)+2)
	for index, field := range fields {
		if index == 0 && !strings.HasPrefix(field, "-") {
			continue
		}
		if strings.HasPrefix(field, "-retention.maxDiskSpaceUsageBytes=") ||
			strings.HasPrefix(field, "-retentionPeriod=") {
			continue
		}
		kept = append(kept, field)
	}
	if len(kept) == 0 || strings.HasPrefix(kept[0], "-") {
		kept = append([]string{base}, kept...)
	}
	if maxDiskGB > 0 {
		kept = append(kept, fmt.Sprintf("-retention.maxDiskSpaceUsageBytes=%d", int64(maxDiskGB)<<30))
	}
	if retentionDays > 0 {
		kept = append(kept, fmt.Sprintf("-retentionPeriod=%dd", retentionDays))
	}

	return strings.Join(kept, " ")
}

// parseStorageEntrypoint reads the effective values back from the entrypoint.
func parseStorageEntrypoint(entrypoint string) (maxDiskGB, retentionDays int) {
	for _, field := range strings.Fields(entrypoint) {
		switch {
		case strings.HasPrefix(field, "-retention.maxDiskSpaceUsageBytes="):
			if value, err := strconv.ParseInt(strings.TrimPrefix(field, "-retention.maxDiskSpaceUsageBytes="), 10, 64); err == nil {
				maxDiskGB = int(value >> 30)
			}
		case strings.HasPrefix(field, "-retentionPeriod="):
			value := strings.TrimSuffix(strings.TrimPrefix(field, "-retentionPeriod="), "d")
			if days, err := strconv.Atoi(value); err == nil {
				retentionDays = days
			}
		}
	}

	return maxDiskGB, retentionDays
}

// deletePluginWiring restores one approved key to its captured static default,
// keeping the approval record so a reinstall does not need a second approval.
func (a *API) deletePluginWiring(w http.ResponseWriter, r *http.Request) {
	if !a.requirePluginManager(w) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	p, ok := a.registry.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "plugin is not registered")
		return
	}
	key := strings.TrimSpace(r.PathValue("key"))
	if !p.Manifest().Capabilities.DeclaresWiring(key) {
		writeError(w, http.StatusBadRequest, "undeclared_wiring_key", "wiring key is not declared by the plugin manifest")
		return
	}
	row, err := a.store.GetPluginWiring(r.Context(), id, key)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "wiring_not_found", "wiring key has no approved entry")
		return
	}
	if err != nil {
		a.serviceError(w, r, err)
		return
	}
	if !row.Approved {
		writeError(w, http.StatusForbidden, "wiring_not_approved", "wiring key was not approved at install time")
		return
	}
	if err := a.store.RestorePluginWiringDefault(r.Context(), id, key); err != nil {
		a.serviceError(w, r, err)
		return
	}
	if err := a.registry.DisableWiring(id, key); err != nil {
		a.serviceError(w, r, err)
		return
	}
	a.recordPluginActivity(r, id, "plugin.wiring.restore", key)
	a.registry.Publish(r.Context(), pluginEventWiringChanged(id, []string{key}))
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) pluginViewByID(id string) (pluginView, bool) {
	entry, ok := a.pluginEntryByID(id)
	if !ok {
		return pluginView{}, false
	}

	return toPluginView(entry), true
}

func (a *API) pluginEntryByID(id string) (config.PluginEntry, bool) {
	for _, entry := range a.pluginEntries() {
		if entry.ID == id {
			return entry, true
		}
	}

	return config.PluginEntry{}, false
}

func (a *API) recordPluginActivity(r *http.Request, pluginID, action, detail string) {
	session, hasSession := sessionFromContext(r.Context())
	actor := "admin"
	if hasSession {
		actor = session.Username
	}
	_ = a.store.RecordHostAudit(context.Background(), &store.HostAudit{
		ID: store.NewID(), At: time.Now().UTC(), Actor: actor,
		SourceIP: requestIP(r), Action: action, Result: "succeeded", Detail: detail,
	})
	kind := "delivery"
	if strings.HasSuffix(action, "restore") {
		kind = "info"
	}
	_ = a.store.RecordPluginEvent(context.Background(), &store.PluginEvent{
		PluginID: pluginID, Kind: kind, Message: detail,
	})
}

func sortedKeys(values map[string]string) []string {
	out := make([]string, 0, len(values))
	for key := range values {
		out = append(out, key)
	}
	sort.Strings(out)

	return out
}
