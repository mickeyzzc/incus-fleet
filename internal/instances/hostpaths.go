package instances

import (
	"fmt"

	"github.com/mickeyzzc/incus-fleet/internal/hostpath"
)

// normalizeHostPaths cleans, de-duplicates and falls back to the default.
func normalizeHostPaths(paths []string) []string {
	return hostpath.Normalize(paths)
}

// AllowedHostPaths returns the effective host path roots.
func (s *Service) AllowedHostPaths() []string {
	return append([]string(nil), s.allowedHostPaths...)
}

// validateHostPath accepts relative names (custom volumes) and absolute host
// paths only when they live under an allowed root. Symlinks are resolved when
// the path exists so a link inside a root cannot escape it.
func (s *Service) validateHostPath(field, value string) error {
	if err := hostpath.Validate(s.allowedHostPaths, field, value); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}

	return nil
}
