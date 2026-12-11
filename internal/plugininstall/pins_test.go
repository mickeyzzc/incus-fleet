package plugininstall

import (
	"strings"
	"testing"
)

func TestVerifyPinnedImage(t *testing.T) {
	const digest = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	cases := []struct {
		name      string
		expected  string
		actual    string
		approvals []string
		ok        bool
	}{
		{name: "unpinned", expected: "", actual: "other", ok: true},
		{name: "matching", expected: digest, actual: digest, ok: true},
		{name: "sha256 prefix", expected: "sha256:" + digest, actual: digitsUpper(digest), ok: true},
		{name: "mismatch", expected: digest, actual: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		{name: "mismatch approved", expected: digest, actual: "0123", approvals: []string{"image.digest"}, ok: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := VerifyPinnedImage("vm-oci", tc.expected, tc.actual, tc.approvals)
			if tc.ok && err != nil {
				t.Fatalf("VerifyPinnedImage() error = %v", err)
			}
			if !tc.ok {
				if err == nil || !strings.Contains(err.Error(), "pinned") {
					t.Fatalf("VerifyPinnedImage() error = %v", err)
				}
			}
		})
	}
}

func digitsUpper(value string) string {
	return strings.ToUpper(value)
}
