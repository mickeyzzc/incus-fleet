package plugin

import (
	"os"
	"path/filepath"
	"testing"
)

// TestExampleManifestsParse keeps the shipped plugin examples honest: a
// manifest that no longer parses is a broken package, and the leases capability
// is validated here like any other.
func TestExampleManifestsParse(t *testing.T) {
	root := filepath.Join("..", "..", "plugins", "examples")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read examples: %v", err)
	}

	found := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(root, entry.Name(), "manifest.yaml")
		raw, err := os.ReadFile(path) //nolint:gosec // repository fixture, not user input
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatalf("read %s: %v", path, err)
		}
		if _, err := ParseManifest(raw); err != nil {
			t.Errorf("%s: %v", path, err)
		}
		found++
	}
	if found == 0 {
		t.Fatal("no example manifests found")
	}
}
