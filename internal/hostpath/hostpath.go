// Package hostpath validates absolute host paths against an allowlist of
// approved roots. Fleet creates directories and configures storage sources on
// hosts it manages; the allowlist keeps those paths inside known locations.
package hostpath

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// DefaultRoots is the conservative root set: Incus's own data directory.
// Operators extend it with storage.allowed_host_paths.
var DefaultRoots = []string{"/var/lib/incus"}

// IsAbsolute reports whether a value names an absolute host path. The fleet
// server is Linux-only, so a leading slash is the portable test; relative
// values are custom volume or dataset names and stay unrestricted.
func IsAbsolute(value string) bool {
	return strings.HasPrefix(strings.TrimSpace(value), "/")
}

// Normalize cleans, de-duplicates and falls back to the default roots.
func Normalize(paths []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		if !IsAbsolute(raw) {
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
		return append([]string(nil), DefaultRoots...)
	}

	return out
}

// Validate accepts relative names and absolute host paths only when they live
// under an allowed root. Symlinks are resolved when the path exists so a link
// inside a root cannot escape it.
func Validate(roots []string, field, value string) error {
	value = strings.TrimSpace(value)
	if value == "" || !IsAbsolute(value) {
		return nil
	}
	cleaned := path.Clean(value)
	if resolved, err := filepath.EvalSymlinks(filepath.FromSlash(cleaned)); err == nil {
		cleaned = filepath.ToSlash(resolved)
	}
	for _, root := range roots {
		if cleaned == root || strings.HasPrefix(cleaned, strings.TrimSuffix(root, "/")+"/") {
			return nil
		}
	}

	return fmt.Errorf("%s %q is outside the allowed host paths (%s)", field, value, strings.Join(roots, ", "))
}
