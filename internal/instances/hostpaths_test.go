package instances

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestValidateHostPath(t *testing.T) {
	svc := New(nil)
	if err := svc.validateHostPath("source", "/var/lib/incus/storage-pools/demo"); err != nil {
		t.Fatalf("allowed path error = %v", err)
	}
	if err := svc.validateHostPath("source", "custom-volume"); err != nil {
		t.Fatalf("volume name error = %v", err)
	}
	for _, bad := range []string{"/", "/etc", "/var/lib/incus/../etc", "/var/lib/incusx", "/var/lib/incus/../../root"} {
		if err := svc.validateHostPath("source", bad); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("path %q error = %v", bad, err)
		}
	}
}

func TestAllowedHostPathsComeFromOptions(t *testing.T) {
	svc := New(nil, WithAllowedHostPaths([]string{"/mnt/data/", "/mnt/data", "relative"}))
	roots := svc.AllowedHostPaths()
	if len(roots) != 1 || roots[0] != "/mnt/data" {
		t.Fatalf("roots = %#v", roots)
	}
	if err := svc.validateHostPath("source", "/mnt/data/incus/pool"); err != nil {
		t.Fatalf("custom root error = %v", err)
	}
	if err := svc.validateHostPath("source", "/var/lib/incus/x"); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("default root should no longer be allowed: %v", err)
	}
}

func TestValidateHostPathResolvesSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	svc := New(nil, WithAllowedHostPaths([]string{root}))
	if err := svc.validateHostPath("source", filepath.Join(root, "inside")); err != nil {
		t.Fatalf("inside error = %v", err)
	}
	if err := svc.validateHostPath("source", link); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("symlink escape error = %v", err)
	}
}
