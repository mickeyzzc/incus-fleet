package store

import (
	"encoding/json"
	"strings"
)

// leaseAnnotationLimit bounds the escape hatch: a few short labels, nothing
// that can smuggle a secret or blow up the detail payload.
const leaseAnnotationLimit = 8

func encodeLeaseAnnotations(values map[string]string) string {
	if len(values) == 0 {
		return ""
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return ""
	}

	return string(raw)
}

func decodeLeaseAnnotations(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}

	return out
}
