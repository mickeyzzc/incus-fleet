package hostpath

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNormalize(t *testing.T) {
	roots := Normalize([]string{"/mnt/data/", "/mnt/data", "relative", "/", "  /srv/incus  "})
	if len(roots) != 2 || roots[0] != "/mnt/data" || roots[1] != "/srv/incus" {
		t.Fatalf("roots = %#v", roots)
	}
	fallback := Normalize(nil)
	if len(fallback) != len(DefaultRoots) || fallback[0] != DefaultRoots[0] {
		t.Fatalf("fallback = %#v", fallback)
	}
	fallback[0] = "/changed"
	if DefaultRoots[0] != "/var/lib/incus" {
		t.Fatal("Normalize leaked the default slice")
	}
}

func TestValidate(t *testing.T) {
	roots := []string{"/var/lib/incus"}
	if err := Validate(roots, "source", "/var/lib/incus/storage-pools/demo"); err != nil {
		t.Fatalf("allowed path error = %v", err)
	}
	if err := Validate(roots, "source", "custom-volume"); err != nil {
		t.Fatalf("volume name error = %v", err)
	}
	if err := Validate(roots, "source", ""); err != nil {
		t.Fatalf("empty value error = %v", err)
	}
	for _, bad := range []string{"/", "/etc", "/var/lib/incus/../etc", "/var/lib/incusx"} {
		if err := Validate(roots, "source", bad); err == nil {
			t.Fatalf("path %q should be rejected", bad)
		}
	}
}

func TestValidateResolvesSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := Validate([]string{root}, "source", filepath.ToSlash(filepath.Join(root, "inside"))); err != nil {
		t.Fatalf("inside error = %v", err)
	}
	if err := Validate([]string{root}, "source", filepath.ToSlash(link)); err == nil {
		t.Fatal("symlink escape should be rejected")
	}
}
