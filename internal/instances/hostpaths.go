package instances

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// DefaultAllowedHostPaths is the conservative root set: Incus's own data
// directory. Operators extend it with storage.allowed_host_paths.
var DefaultAllowedHostPaths = []string{"/var/lib/incus"}

// isHostPath reports whether a value names an absolute host path. The fleet
// server is Linux-only, so a leading slash is the portable test; relative
// values are custom volume or dataset names and stay unrestricted.
func isHostPath(value string) bool {
	return strings.HasPrefix(strings.TrimSpace(value), "/")
}

// normalizeHostPaths cleans, de-duplicates and falls back to the default.
func normalizeHostPaths(paths []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		if !isHostPath(raw) {
			continue
		}
		cleaned := path.Clean(strings.TrimSpace(raw))
		if cleaned == "/" {
			continue
		}
		if _, ok := seen[cleaned]; ok {
			continue
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	if len(out) == 0 {
		return append([]string(nil), DefaultAllowedHostPaths...)
	}

	return out
}

// AllowedHostPaths returns the effective host path roots.
func (s *Service) AllowedHostPaths() []string {
	return append([]string(nil), s.allowedHostPaths...)
}

// validateHostPath accepts relative names (custom volumes) and absolute host
// paths only when they live under an allowed root. Symlinks are resolved when
// the path exists so a link inside a root cannot escape it.
func (s *Service) validateHostPath(field, value string) error {
	value = strings.TrimSpace(value)
	if value == "" || !isHostPath(value) {
		return nil
	}
	cleaned := path.Clean(value)
	if resolved, err := filepath.EvalSymlinks(filepath.FromSlash(cleaned)); err == nil {
		cleaned = filepath.ToSlash(resolved)
	}
	for _, root := range s.allowedHostPaths {
		if cleaned == root || strings.HasPrefix(cleaned, strings.TrimSuffix(root, "/")+"/") {
			return nil
		}
	}

	return fmt.Errorf("%w: %s %q is outside the allowed host paths (%s)",
		ErrInvalidRequest, field, value, strings.Join(s.allowedHostPaths, ", "))
}
