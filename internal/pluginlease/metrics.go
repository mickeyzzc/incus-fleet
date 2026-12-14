package pluginlease

import (
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/mickeyzzc/incus-fleet/internal/store"
)

// Admission results and reasons are exported as labels. Keep them short and
// bounded: a reason per error branch, never a raw error string.
const (
	// ResultOK means the lease was admitted and its instance started.
	ResultOK = "ok"
	// ResultRejected means admission failed before a worker existed.
	ResultRejected = "rejected"
)

// Bucket boundaries are chosen for the two operations that matter: how long a
// worker takes to become usable, and how late the reaper runs.
var (
	admissionBuckets = []float64{0.25, 0.5, 1, 2, 5, 10, 30, 60, 120, 300}
	reapDelayBuckets = []float64{1, 5, 15, 30, 60, 300, 900, 3600}
)

// BucketSnapshot is one cumulative histogram bucket. LE is +Inf for the last
// bucket.
type BucketSnapshot struct {
	LE    float64 `json:"le"`
	Count uint64  `json:"count"`
}

// MarshalJSON renders the +Inf bucket as "+Inf": encoding/json cannot encode
// a float infinity, and the plugin detail API would otherwise fail wholesale.
func (b BucketSnapshot) MarshalJSON() ([]byte, error) {
	if math.IsInf(b.LE, 1) {
		return []byte(`{"le":"+Inf","count":` + strconv.FormatUint(b.Count, 10) + `}`), nil
	}
	type bucket BucketSnapshot

	return json.Marshal(bucket(b))
}

// UnmarshalJSON accepts both a numeric bound and the "+Inf" sentinel, so a
// client can round-trip a snapshot through the API.
func (b *BucketSnapshot) UnmarshalJSON(data []byte) error {
	var raw struct {
		LE    json.RawMessage `json:"le"`
		Count uint64          `json:"count"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	b.Count = raw.Count
	trimmed := strings.TrimSpace(string(raw.LE))
	if trimmed == `"+Inf"` || trimmed == `"Inf"` {
		b.LE = math.Inf(1)

		return nil
	}

	return json.Unmarshal(raw.LE, &b.LE)
}

// HistogramSnapshot is a Prometheus-compatible cumulative histogram.
type HistogramSnapshot struct {
	Buckets []BucketSnapshot `json:"buckets"`
	Sum     float64          `json:"sum"`
	Count   uint64           `json:"count"`
}

// AdmissionSnapshot is one (plugin, result, reason) admission counter plus its
// latency distribution.
type AdmissionSnapshot struct {
	Plugin   string            `json:"plugin"`
	Result   string            `json:"result"`
	Reason   string            `json:"reason,omitempty"`
	Count    uint64            `json:"count"`
	Duration HistogramSnapshot `json:"duration"`
}

// ReapSnapshot is one (plugin, result) reaper counter plus the delay between
// expiry and deletion.
type ReapSnapshot struct {
	Plugin string            `json:"plugin"`
	Result string            `json:"result"`
	Count  uint64            `json:"count"`
	Delay  HistogramSnapshot `json:"delay"`
}

// MetricsSnapshot is a point-in-time copy safe to hand to the telemetry
// exporter without holding the service lock.
type MetricsSnapshot struct {
	Admissions []AdmissionSnapshot `json:"admissions"`
	Reaps      []ReapSnapshot      `json:"reaps"`
}

type histogram struct {
	upper  []float64
	counts []uint64
	sum    float64
	count  uint64
}

func newHistogram(upper []float64) *histogram {
	return &histogram{upper: append([]float64(nil), upper...), counts: make([]uint64, len(upper)+1)}
}

func (h *histogram) observe(value float64) {
	if math.IsNaN(value) || value < 0 {
		return
	}
	h.sum += value
	h.count++
	for i, upper := range h.upper {
		if value <= upper {
			h.counts[i]++

			return
		}
	}
	h.counts[len(h.upper)]++
}

func (h *histogram) snapshot() HistogramSnapshot {
	out := HistogramSnapshot{
		Buckets: make([]BucketSnapshot, 0, len(h.upper)+1),
		Sum:     h.sum,
		Count:   h.count,
	}
	var cumulative uint64
	for i, upper := range h.upper {
		cumulative += h.counts[i]
		out.Buckets = append(out.Buckets, BucketSnapshot{LE: upper, Count: cumulative})
	}
	cumulative += h.counts[len(h.upper)]
	out.Buckets = append(out.Buckets, BucketSnapshot{LE: math.Inf(1), Count: cumulative})

	return out
}

type admissionKey struct {
	plugin string
	result string
	reason string
}

type reapKey struct {
	plugin string
	result string
}

type metrics struct {
	mu         sync.Mutex
	admissions map[admissionKey]*histogram
	reaps      map[reapKey]*histogram
}

func newMetrics() *metrics {
	return &metrics{
		admissions: make(map[admissionKey]*histogram),
		reaps:      make(map[reapKey]*histogram),
	}
}

func (m *metrics) observeAdmission(plugin, result, reason string, seconds float64) {
	m.mu.Lock()
	key := admissionKey{plugin: plugin, result: result, reason: reason}
	entry, ok := m.admissions[key]
	if !ok {
		entry = newHistogram(admissionBuckets)
		m.admissions[key] = entry
	}
	entry.observe(seconds)
	m.mu.Unlock()
}

func (m *metrics) observeReap(plugin, result string, seconds float64) {
	m.mu.Lock()
	key := reapKey{plugin: plugin, result: result}
	entry, ok := m.reaps[key]
	if !ok {
		entry = newHistogram(reapDelayBuckets)
		m.reaps[key] = entry
	}
	entry.observe(seconds)
	m.mu.Unlock()
}

func (m *metrics) snapshot() MetricsSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := MetricsSnapshot{
		Admissions: make([]AdmissionSnapshot, 0, len(m.admissions)),
		Reaps:      make([]ReapSnapshot, 0, len(m.reaps)),
	}
	for key, entry := range m.admissions {
		out.Admissions = append(out.Admissions, AdmissionSnapshot{
			Plugin: key.plugin, Result: key.result, Reason: key.reason,
			Count: entry.count, Duration: entry.snapshot(),
		})
	}
	for key, entry := range m.reaps {
		out.Reaps = append(out.Reaps, ReapSnapshot{
			Plugin: key.plugin, Result: key.result,
			Count: entry.count, Delay: entry.snapshot(),
		})
	}
	sort.Slice(out.Admissions, func(i, j int) bool {
		a, b := out.Admissions[i], out.Admissions[j]
		if a.Plugin != b.Plugin {
			return a.Plugin < b.Plugin
		}
		if a.Result != b.Result {
			return a.Result < b.Result
		}

		return a.Reason < b.Reason
	})
	sort.Slice(out.Reaps, func(i, j int) bool {
		if out.Reaps[i].Plugin != out.Reaps[j].Plugin {
			return out.Reaps[i].Plugin < out.Reaps[j].Plugin
		}

		return out.Reaps[i].Result < out.Reaps[j].Result
	})

	return out
}

// ForPlugin returns the counters that belong to one plugin. The plugin detail
// API uses it so one plugin never sees another's admission failures.
func (m MetricsSnapshot) ForPlugin(pluginID string) MetricsSnapshot {
	out := MetricsSnapshot{}
	for _, admission := range m.Admissions {
		if admission.Plugin == pluginID {
			out.Admissions = append(out.Admissions, admission)
		}
	}
	for _, reap := range m.Reaps {
		if reap.Plugin == pluginID {
			out.Reaps = append(out.Reaps, reap)
		}
	}

	return out
}

// admissionReason maps a failed admission to a stable, low-cardinality label.
func admissionReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrDisabled):
		return "disabled"
	case errors.Is(err, ErrCapabilityNotDeclared):
		return "capability"
	case errors.Is(err, ErrNotInstalled):
		return "not_installed"
	case errors.Is(err, ErrNetworkUnconfigured):
		return "network"
	case errors.Is(err, ErrInvalidRequest):
		return "invalid"
	case errors.Is(err, store.ErrLeaseQuota):
		return "quota"
	case errors.Is(err, store.ErrConflict):
		return "conflict"
	default:
		return "error"
	}
}
