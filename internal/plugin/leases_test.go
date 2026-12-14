package plugin

import (
	"strings"
	"testing"
)

func leaseManifestYAML(leases string) string {
	return `
schema: fleet-plugin/v1
id: runner-manager
name: Runner manager
version: 1.0.0
tier: community
artifact:
  image:
    source: registry
    reference: example.com/plugins/runner-manager:1.0.0
    architectures: [amd64]
install:
  defaults:
    cpu: 1
    memory_mb: 512
    root_disk_gb: 10
    network: managed
  data_disk:
    required: false
    default_gb: 10
    filesystem: ext4
    mount_point: /data
capabilities:
  deploy_instance: true
` + leases + `
health:
  endpoint: /healthz
`
}

func TestLeasesCapabilityAcceptsValidBlock(t *testing.T) {
	raw := leaseManifestYAML(`  leases:
    images: [runner-amd64, runner-arm64]
    clone_from: [runner-template]
    max_concurrent: 4
    max_cpu: 16
    max_memory_mb: 16384
    max_ttl_seconds: 3600
    name_prefix: job
`)
	manifest, err := ParseManifest([]byte(raw))
	if err != nil {
		t.Fatalf("ParseManifest() error = %v", err)
	}
	leases := manifest.Capabilities.Leases
	if !leases.Declared() || leases.MaxConcurrent != 4 || leases.MaxTTLSeconds != 3600 {
		t.Fatalf("leases = %#v", leases)
	}
}

func TestLeasesCapabilityRejectsInvalidBlocks(t *testing.T) {
	cases := map[string]string{
		"no images": `  leases:
    max_concurrent: 2
    max_ttl_seconds: 60
`,
		"concurrency": `  leases:
    images: [runner]
    max_concurrent: 99
    max_ttl_seconds: 60
`,
		"ttl too short": `  leases:
    images: [runner]
    max_concurrent: 2
    max_ttl_seconds: 5
`,
		"ttl too long": `  leases:
    images: [runner]
    max_concurrent: 2
    max_ttl_seconds: 90000
`,
		"bad prefix": `  leases:
    images: [runner]
    max_concurrent: 2
    max_ttl_seconds: 60
    name_prefix: "Job_Bad"
`,
		"duplicate image": `  leases:
    images: [runner, runner]
    max_concurrent: 2
    max_ttl_seconds: 60
`,
	}
	for name, leases := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseManifest([]byte(leaseManifestYAML(leases)))
			if err == nil || !strings.Contains(err.Error(), "leases") {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestLeasesCapabilityIsCommunityAllowed(t *testing.T) {
	raw := leaseManifestYAML(`  leases:
    images: [runner]
    max_concurrent: 1
    max_ttl_seconds: 60
`)
	if _, err := ParseManifest([]byte(raw)); err != nil {
		t.Fatalf("community plugin with leases rejected: %v", err)
	}
}
