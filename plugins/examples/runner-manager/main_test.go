package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testConfig() Config {
	return Config{
		FleetURL: "http://192.0.2.10:8080", FleetToken: "fleet-token",
		PluginID: "runner-manager", GiteaURL: "http://192.0.2.20:3000",
		GiteaToken: "gitea-token", Repo: "MiBeeStudio/mibeescout",
		Labels: []string{"scout-android"}, WorkerImage: "scout-runner-amd64",
		WorkerCPU: 6, WorkerMemoryMB: 6144, WorkerDiskGB: 40,
		LeaseTTL: 1800, ClaimSecret: "claim", WebhookSecret: "hook",
	}
}

func sign(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)

	return hex.EncodeToString(mac.Sum(nil))
}

func webhookBody(t *testing.T, action string, jobID int64, labels []string) []byte {
	t.Helper()
	payload := map[string]any{
		"action":       action,
		"workflow_job": map[string]any{"id": jobID, "labels": labels, "status": action},
		"repository":   map[string]any{"full_name": "MiBeeStudio/mibeescout"},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func postWebhook(t *testing.T, m *Manager, body []byte, secret string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhook/gitea", bytesReader(body))
	req.Header.Set("X-Gitea-Signature", sign(body, secret))
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, req)

	return rec
}

func bytesReader(body []byte) io.Reader { return &byteSliceReader{body: body} }

type byteSliceReader struct {
	body []byte
	at   int
}

func (r *byteSliceReader) Read(p []byte) (int, error) {
	if r.at >= len(r.body) {
		return 0, io.EOF
	}
	n := copy(p, r.body[r.at:])
	r.at += n

	return n, nil
}

func TestQueuedWebhookCreatesLeaseAndClaimsOnce(t *testing.T) {
	var leased LeaseRequest
	fleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fleet-token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/plugins/runner-manager/leases":
			if err := json.NewDecoder(r.Body).Decode(&leased); err != nil {
				t.Errorf("decode lease request: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"lease-1","instance":"job-runner-manager-abc12345","state":"running"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fleet.Close()

	git := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/MiBeeStudio/mibeescout/actions/runners/registration-token" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"token":"reg-once"}`))
	}))
	defer git.Close()

	cfg := testConfig()
	cfg.FleetURL, cfg.GiteaURL = fleet.URL, git.URL
	m := NewManager(cfg, discard())
	m.now = func() time.Time { return time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC) }

	rec := postWebhook(t, m, webhookBody(t, "queued", 42, []string{"scout-android"}), "hook")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("webhook = %d body=%s", rec.Code, rec.Body.String())
	}
	if leased.Image != "scout-runner-amd64" || leased.TTLSeconds != 1800 || leased.IdempotencyKey != "job:42" {
		t.Fatalf("lease request = %#v", leased)
	}
	if leased.Annotations["job"] != "42" || leased.Annotations["repo"] != "MiBeeStudio/mibeescout" {
		t.Fatalf("annotations = %#v", leased.Annotations)
	}

	claim := httptest.NewRequest(http.MethodGet, "/claim?instance=job-runner-manager-abc12345", nil)
	claim.Header.Set("X-Claim-Secret", "claim")
	claimRec := httptest.NewRecorder()
	m.Handler().ServeHTTP(claimRec, claim)
	if claimRec.Code != http.StatusOK {
		t.Fatalf("claim = %d body=%s", claimRec.Code, claimRec.Body.String())
	}
	var payload struct {
		Token  string   `json:"token"`
		Labels []string `json:"labels"`
	}
	if err := json.Unmarshal(claimRec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Token != "reg-once" || len(payload.Labels) != 1 {
		t.Fatalf("claim payload = %#v", payload)
	}

	again := httptest.NewRequest(http.MethodGet, "/claim?instance=job-runner-manager-abc12345", nil)
	again.Header.Set("X-Claim-Secret", "claim")
	againRec := httptest.NewRecorder()
	m.Handler().ServeHTTP(againRec, again)
	if againRec.Code != http.StatusNotFound {
		t.Fatalf("second claim = %d", againRec.Code)
	}
}

func TestWebhookRejectsBadSignatureAndForeignLabels(t *testing.T) {
	m := NewManager(testConfig(), discard())
	body := webhookBody(t, "queued", 7, []string{"scout-android"})

	req := httptest.NewRequest(http.MethodPost, "/webhook/gitea", bytesReader(body))
	req.Header.Set("X-Gitea-Signature", sign(body, "wrong"))
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature = %d", rec.Code)
	}

	rec = postWebhook(t, m, webhookBody(t, "queued", 8, []string{"linux-amd64:host"}), "hook")
	if rec.Code != http.StatusOK {
		t.Fatalf("foreign label = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestCompletedWebhookReleasesMatchingLease(t *testing.T) {
	released := ""
	fleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"leases":[{"id":"lease-9","instance":"job-x","state":"running","annotations":{"job":"42"}}]}`))
		case r.Method == http.MethodDelete:
			released = r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer fleet.Close()

	cfg := testConfig()
	cfg.FleetURL = fleet.URL
	m := NewManager(cfg, discard())

	rec := postWebhook(t, m, webhookBody(t, "completed", 42, nil), "hook")
	if rec.Code != http.StatusOK {
		t.Fatalf("completed = %d body=%s", rec.Code, rec.Body.String())
	}
	if released != "/api/v1/plugins/runner-manager/leases/lease-9" {
		t.Fatalf("released = %q", released)
	}
}

func TestLoadConfigRequiresCredentials(t *testing.T) {
	for _, key := range []string{
		"FLEET_URL", "fleet_url", "FLEET_TOKEN", "fleet_token", "GITEA_URL", "gitea_url",
		"GITEA_TOKEN", "gitea_token", "GITEA_REPO", "gitea_repo", "WORKER_IMAGE", "worker_image",
		"WEBHOOK_SECRET", "webhook_secret",
	} {
		t.Setenv(key, "")
	}
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected missing configuration error")
	}

	t.Setenv("fleet_url", "http://192.0.2.10:8080")
	t.Setenv("fleet_token", "t")
	t.Setenv("gitea_url", "http://192.0.2.20:3000")
	t.Setenv("gitea_token", "g")
	t.Setenv("gitea_repo", "MiBeeStudio/mibeescout")
	t.Setenv("worker_image", "scout-runner-amd64")
	t.Setenv("webhook_secret", "hook")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.PluginID != "runner-manager" || cfg.LeaseTTL != 1800 || cfg.Addr == "" {
		t.Fatalf("cfg = %#v", cfg)
	}
	if cfg.WorkerCPU != 6 || cfg.WorkerMemoryMB != 6144 || cfg.WorkerDiskGB != 40 {
		t.Fatalf("worker defaults = %d/%d/%d", cfg.WorkerCPU, cfg.WorkerMemoryMB, cfg.WorkerDiskGB)
	}
}

func TestLoadConfigWorkerResources(t *testing.T) {
	for _, key := range []string{
		"FLEET_URL", "fleet_url", "FLEET_TOKEN", "fleet_token", "GITEA_URL", "gitea_url",
		"GITEA_TOKEN", "gitea_token", "GITEA_REPO", "gitea_repo", "WORKER_IMAGE", "worker_image",
		"WEBHOOK_SECRET", "webhook_secret", "WORKER_CPU", "worker_cpu", "WORKER_MEMORY_MB",
		"worker_memory_mb", "WORKER_DISK_GB", "worker_disk_gb",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("fleet_url", "http://192.0.2.10:8080")
	t.Setenv("fleet_token", "t")
	t.Setenv("gitea_url", "http://192.0.2.20:3000")
	t.Setenv("gitea_token", "g")
	t.Setenv("gitea_repo", "MiBeeStudio/mibeescout")
	t.Setenv("worker_image", "scout-runner-amd64")
	t.Setenv("webhook_secret", "hook")
	t.Setenv("worker_cpu", "4")
	t.Setenv("worker_memory_mb", "8192")
	t.Setenv("worker_disk_gb", "50")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.WorkerCPU != 4 || cfg.WorkerMemoryMB != 8192 || cfg.WorkerDiskGB != 50 {
		t.Fatalf("worker resources = %d/%d/%d", cfg.WorkerCPU, cfg.WorkerMemoryMB, cfg.WorkerDiskGB)
	}
	t.Setenv("worker_cpu", "lots")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected invalid worker_cpu error")
	}
}

func TestPollProvisionsQueuedJobAndReleasesCompleted(t *testing.T) {
	jobStatus := "queued"
	var posted LeaseRequest
	released := ""
	fleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/plugins/runner-manager/leases":
			if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
				t.Errorf("decode lease: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"lease-1","instance":"job-runner-manager-poll0001","state":"running"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/plugins/runner-manager/leases":
			if posted.IdempotencyKey == "" {
				_, _ = w.Write([]byte(`{"leases":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"leases":[{"id":"lease-1","instance":"job-runner-manager-poll0001","state":"running","annotations":{"job":"847","run":"305","repo":"MiBeeStudio/ci-runner-demo"}}]}`))
		case r.Method == http.MethodDelete:
			released = r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fleet.Close()

	git := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":305,"status":"queued"}]}`))
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runs/305/jobs":
			_, _ = w.Write([]byte(`{"jobs":[{"id":847,"status":"` + jobStatus + `","labels":["scout-android"]}]}`))
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runners/registration-token":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"reg-poll"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer git.Close()

	cfg := testConfig()
	cfg.FleetURL, cfg.GiteaURL = fleet.URL, git.URL
	m := NewManager(cfg, discard())

	ctx := context.Background()
	m.pollOnce(ctx)
	if posted.Image != "scout-runner-amd64" || posted.IdempotencyKey != "job:847" {
		t.Fatalf("lease request = %#v", posted)
	}
	if posted.CPU != 6 || posted.MemoryMB != 6144 || posted.RootDiskSize != "40GiB" {
		t.Fatalf("lease resources = %d cpu / %d MiB / %q", posted.CPU, posted.MemoryMB, posted.RootDiskSize)
	}
	if posted.Annotations["run"] != "305" || posted.Annotations["job"] != "847" {
		t.Fatalf("annotations = %#v", posted.Annotations)
	}
	m.mu.Lock()
	_, claimed := m.claims["job-runner-manager-poll0001"]
	m.mu.Unlock()
	if !claimed {
		t.Fatal("poll did not store a pending claim")
	}

	jobStatus = "completed"
	m.pollOnce(ctx)
	if released != "/api/v1/plugins/runner-manager/leases/lease-1" {
		t.Fatalf("released = %q", released)
	}
	m.mu.Lock()
	_, stillClaimed := m.claims["job-runner-manager-poll0001"]
	m.mu.Unlock()
	if stillClaimed {
		t.Fatal("claim survived the release")
	}
}

func TestQueuedJobsOrderAndRunnerLookup(t *testing.T) {
	git := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":341},{"id":340}]}`))
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runs/341/jobs":
			_, _ = w.Write([]byte(`{"jobs":[{"id":900,"status":"queued","labels":["scout-android"]}]}`))
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runs/340/jobs":
			_, _ = w.Write([]byte(`{"jobs":[{"id":899,"status":"queued","labels":["scout-android"]}]}`))
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runners":
			_, _ = w.Write([]byte(`{"runners":[{"name":"job-runner-manager-abc"},{"name":" "}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer git.Close()
	client := &GiteaClient{BaseURL: git.URL, Token: "t"}
	jobs, err := client.QueuedJobs(context.Background(), "MiBeeStudio/mibeescout")
	if err != nil {
		t.Fatalf("QueuedJobs() error = %v", err)
	}
	if len(jobs) != 2 || jobs[0].ID != 899 || jobs[1].ID != 900 {
		t.Fatalf("queued jobs order = %#v", jobs)
	}
	names, err := client.Runners(context.Background(), "MiBeeStudio/mibeescout")
	if err != nil {
		t.Fatalf("Runners() error = %v", err)
	}
	if _, ok := names["job-runner-manager-abc"]; !ok || len(names) != 1 {
		t.Fatalf("runner names = %#v", names)
	}
}

func TestPollReleasesLeaseAfterWorkerExited(t *testing.T) {
	released := []string{}
	fleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"leases":[{"id":"lease-1","instance":"job-1","state":"running","annotations":{"job":"900","run":"341","repo":"MiBeeStudio/mibeescout"}}]}`))
		case http.MethodDelete:
			released = append(released, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer fleet.Close()
	git := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":341}]}`))
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runs/341/jobs":
			_, _ = w.Write([]byte(`{"jobs":[{"id":900,"status":"queued","labels":["scout-android"]}]}`))
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runners":
			_, _ = w.Write([]byte(`{"runners":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer git.Close()
	cfg := testConfig()
	cfg.FleetURL, cfg.GiteaURL = fleet.URL, git.URL
	m := NewManager(cfg, discard())

	m.pollOnce(context.Background())
	if len(released) != 0 {
		t.Fatalf("released after one absent poll: %#v", released)
	}
	m.pollOnce(context.Background())
	if len(released) != 1 || released[0] != "/api/v1/plugins/runner-manager/leases/lease-1" {
		t.Fatalf("released = %#v", released)
	}
}

func TestPollKeepsLeaseWhileRunnerPresent(t *testing.T) {
	released := []string{}
	fleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			released = append(released, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write([]byte(`{"leases":[{"id":"lease-1","instance":"job-1","state":"running","annotations":{"job":"900","run":"341"}}]}`))
	}))
	defer fleet.Close()
	git := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":341}]}`))
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runs/341/jobs":
			_, _ = w.Write([]byte(`{"jobs":[{"id":900,"status":"queued","labels":["scout-android"]}]}`))
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runners":
			_, _ = w.Write([]byte(`{"runners":[{"name":"job-1"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer git.Close()
	cfg := testConfig()
	cfg.FleetURL, cfg.GiteaURL = fleet.URL, git.URL
	m := NewManager(cfg, discard())
	m.pollOnce(context.Background())
	m.pollOnce(context.Background())
	if len(released) != 0 {
		t.Fatalf("released while runner present: %#v", released)
	}
}

func TestPollKeepsLeaseWithPendingClaim(t *testing.T) {
	released := []string{}
	fleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			released = append(released, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write([]byte(`{"leases":[{"id":"lease-1","instance":"job-1","state":"running","annotations":{"job":"900","run":"341"}}]}`))
	}))
	defer fleet.Close()
	git := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":341}]}`))
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runs/341/jobs":
			_, _ = w.Write([]byte(`{"jobs":[{"id":900,"status":"queued","labels":["scout-android"]}]}`))
		case "/api/v1/repos/MiBeeStudio/mibeescout/actions/runners":
			_, _ = w.Write([]byte(`{"runners":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer git.Close()
	cfg := testConfig()
	cfg.FleetURL, cfg.GiteaURL = fleet.URL, git.URL
	m := NewManager(cfg, discard())
	m.claims["job-1"] = PendingClaim{Token: "reg", GiteaURL: git.URL, Labels: cfg.Labels, Expires: time.Now().Add(time.Minute)}
	m.pollOnce(context.Background())
	m.pollOnce(context.Background())
	if len(released) != 0 {
		t.Fatalf("released with pending claim: %#v", released)
	}
}

func TestIsQuotaExceeded(t *testing.T) {
	if isQuotaExceeded(nil) || isQuotaExceeded(errors.New("other")) {
		t.Fatal("unexpected quota classification")
	}
	if !isQuotaExceeded(errors.New("fleet lease: 429 Too Many Requests: lease_quota_exceeded")) {
		t.Fatal("quota error not detected")
	}
}

func TestTerminalJobStatus(t *testing.T) {
	for _, status := range []string{"success", "failure", "cancelled", "SKIPPED", "completed", "missing"} {
		if !terminalJobStatus(status) {
			t.Fatalf("%q should be terminal", status)
		}
	}
	for _, status := range []string{"queued", "waiting", "in_progress", "blocked"} {
		if terminalJobStatus(status) {
			t.Fatalf("%q should not be terminal", status)
		}
	}
}
