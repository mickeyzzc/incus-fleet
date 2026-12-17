// Command runner-manager runs Gitea Actions jobs in disposable fleet leases.
//
// The manager is a long-lived plugin instance. It receives Gitea
// workflow_job webhooks, asks fleet for one instance per queued job, and hands
// each worker a single-use registration token through a claim endpoint. The
// worker holds no fleet credential; fleet holds no Gitea credential.
package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config is the manager's runtime configuration. Values come from the
// environment, which systemd exports from /etc/fleet-plugin/config.env.
type Config struct {
	Addr           string
	FleetURL       string
	FleetToken     string
	PluginID       string
	GiteaURL       string
	GiteaToken     string
	Repo           string
	Labels         []string
	WorkerImage    string
	WorkerCPU      int
	WorkerMemoryMB int
	WorkerDiskGB   int
	LeaseTTL       int
	ClaimSecret    string
	WebhookSecret  string
	ClaimTTL       time.Duration
	// PollInterval enables the Gitea polling fallback (0 disables it). The
	// webhook stays the fast path; polling works where Gitea refuses private
	// webhook targets.
	PollInterval time.Duration
}

// PendingClaim is one worker's one-time registration hand-off.
type PendingClaim struct {
	Token    string
	GiteaURL string
	Labels   []string
	Expires  time.Time
}

// Manager receives webhooks, mints tokens and drives the lease API.
type Manager struct {
	cfg   Config
	fleet *FleetClient
	gitea *GiteaClient
	log   *slog.Logger
	now   func() time.Time

	mu     sync.Mutex
	claims map[string]PendingClaim
	// absent counts consecutive polls where a lease's worker was neither
	// pending claim nor registered as a Gitea runner. Two consecutive misses
	// mean the ephemeral worker exited (possibly after running another job).
	absent map[string]int
}

// NewManager builds a manager with the production HTTP clients.
func NewManager(cfg Config, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}

	return &Manager{
		cfg: cfg,
		fleet: &FleetClient{
			BaseURL: strings.TrimRight(cfg.FleetURL, "/"),
			Token:   cfg.FleetToken,
			Plugin:  cfg.PluginID,
			// Creating a lease starts a container; a large worker image can
			// take well over a minute to unpack on a slow pool.
			HTTP: &http.Client{Timeout: 10 * time.Minute},
		},
		gitea: &GiteaClient{
			BaseURL: strings.TrimRight(cfg.GiteaURL, "/"),
			Token:   cfg.GiteaToken,
			HTTP:    &http.Client{Timeout: 30 * time.Second},
		},
		log:    log,
		now:    time.Now,
		claims: map[string]PendingClaim{},
		absent: map[string]int{},
	}
}

// Handler returns the manager's HTTP surface.
func (m *Manager) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook/gitea", m.handleWebhook)
	mux.HandleFunc("GET /claim", m.handleClaim)
	mux.HandleFunc("GET /healthz", m.handleHealth)
	mux.HandleFunc("GET /", m.handleStatus)

	return mux
}

func (m *Manager) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "plugin": m.cfg.PluginID})
}

func (m *Manager) handleStatus(w http.ResponseWriter, r *http.Request) {
	active, err := m.fleet.ListLeases(r.Context(), true)
	status := "ok"
	if err != nil {
		status = "degraded: " + err.Error()
	}
	m.mu.Lock()
	pending := len(m.claims)
	m.mu.Unlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Gitea runner manager</title>
<style>body{font:14px/1.5 system-ui,sans-serif;margin:32px;max-width:960px}
table{border-collapse:collapse;width:100%%}th,td{text-align:left;padding:6px 8px;border-bottom:1px solid #ddd}
code{background:#f4f4f4;padding:1px 4px;border-radius:4px}</style></head>
<body><h1>Gitea runner manager</h1>
<p>repository <code>%s</code> · labels <code>%s</code> · worker image <code>%s</code></p>
<p>status: %s · pending claims: %d</p>
<h2>Active leases</h2>
<table><tr><th>instance</th><th>state</th><th>purpose</th><th>expires</th></tr>%s</table>
</body></html>`, m.cfg.Repo, strings.Join(m.cfg.Labels, ","), m.cfg.WorkerImage,
		htmlEscape(status), pending, leaseRows(active))
}

func leaseRows(leases []Lease) string {
	var b strings.Builder
	for _, lease := range leases {
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%s</td><td>%s</td><td>%s</td></tr>",
			htmlEscape(lease.Instance), htmlEscape(lease.State),
			htmlEscape(lease.Purpose), htmlEscape(lease.ExpiresAt))
	}

	return b.String()
}

// webhookEvent is the subset of Gitea's workflow_job payload the manager needs.
type webhookEvent struct {
	Action      string `json:"action"`
	WorkflowJob struct {
		ID     int64    `json:"id"`
		Status string   `json:"status"`
		Labels []string `json:"labels"`
	} `json:"workflow_job"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

func (m *Manager) handleWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body: "+err.Error())
		return
	}
	if !m.validSignature(r.Header, body) {
		writeError(w, http.StatusUnauthorized, "invalid webhook signature")
		return
	}

	var event webhookEvent
	if err := json.Unmarshal(body, &event); err != nil {
		writeError(w, http.StatusBadRequest, "invalid payload")
		return
	}
	if m.cfg.Repo != "" && event.Repository.FullName != "" && event.Repository.FullName != m.cfg.Repo {
		writeJSON(w, http.StatusOK, map[string]any{"ignored": "repository", "repo": event.Repository.FullName})
		return
	}

	switch event.Action {
	case "queued":
		m.provision(r, w, event)
	case "completed":
		m.releaseJob(r, w, event)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ignored": event.Action})
	}
}

func (m *Manager) provision(r *http.Request, w http.ResponseWriter, event webhookEvent) {
	if !labelsMatch(event.WorkflowJob.Labels, m.cfg.Labels) {
		writeJSON(w, http.StatusOK, map[string]any{"ignored": "labels", "labels": event.WorkflowJob.Labels})
		return
	}
	lease, err := m.provisionJob(r.Context(), event.WorkflowJob.ID, 0, event.WorkflowJob.Labels)
	if err != nil {
		m.log.Error("provision job", "job", event.WorkflowJob.ID, "error", err)
		writeError(w, http.StatusBadGateway, "lease provisioning failed")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"lease": lease.ID, "instance": lease.Instance})
}

// provisionJob mints one registration token and asks fleet for one worker. It
// is shared by the webhook and the poller; the idempotency key makes a job that
// both paths observe produce a single lease.
func (m *Manager) provisionJob(ctx context.Context, jobID, runID int64, labels []string) (*Lease, error) {
	token, err := m.gitea.RegistrationToken(ctx, m.cfg.Repo)
	if err != nil {
		return nil, fmt.Errorf("gitea registration token: %w", err)
	}
	annotations := map[string]string{
		"job":  strconv.FormatInt(jobID, 10),
		"repo": m.cfg.Repo,
	}
	if runID > 0 {
		annotations["run"] = strconv.FormatInt(runID, 10)
	}
	lease, err := m.fleet.CreateLease(ctx, LeaseRequest{
		Image:          m.cfg.WorkerImage,
		CPU:            m.cfg.WorkerCPU,
		MemoryMB:       m.cfg.WorkerMemoryMB,
		RootDiskSize:   strconv.Itoa(m.cfg.WorkerDiskGB) + "GiB",
		TTLSeconds:     m.cfg.LeaseTTL,
		Purpose:        "gitea-job",
		IdempotencyKey: "job:" + strconv.FormatInt(jobID, 10),
		Annotations:    annotations,
	})
	if err != nil {
		return nil, fmt.Errorf("fleet lease: %w", err)
	}

	m.mu.Lock()
	m.claims[lease.Instance] = PendingClaim{
		Token: token, GiteaURL: m.cfg.GiteaURL, Labels: m.cfg.Labels,
		Expires: m.now().Add(m.claimTTL()),
	}
	m.mu.Unlock()
	m.log.Info("lease provisioned", "job", jobID, "instance", lease.Instance, "lease", lease.ID)
	if lease.Instance == "" {
		return nil, fmt.Errorf("fleet returned a lease without an instance")
	}

	return lease, nil
}

func (m *Manager) releaseJob(r *http.Request, w http.ResponseWriter, event webhookEvent) {
	released, err := m.releaseByJobID(r.Context(), event.WorkflowJob.ID)
	if err != nil {
		m.log.Warn("release lease", "job", event.WorkflowJob.ID, "error", err)
		writeError(w, http.StatusBadGateway, "fleet release failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"released": released})
}

// releaseByJobID releases every active lease that belongs to one job and
// returns the lease id it released (empty when nothing matched).
func (m *Manager) releaseByJobID(ctx context.Context, jobID int64) (string, error) {
	leases, err := m.fleet.ListLeases(ctx, false)
	if err != nil {
		return "", fmt.Errorf("fleet lease list: %w", err)
	}
	job := strconv.FormatInt(jobID, 10)
	for _, lease := range leases {
		if lease.Annotations["job"] != job {
			continue
		}
		if err := m.fleet.ReleaseLease(ctx, lease.ID); err != nil {
			return "", fmt.Errorf("fleet release %s: %w", lease.ID, err)
		}
		m.forgetClaims(lease.Instance)

		return lease.ID, nil
	}

	return "", nil
}

// pollOnce reconciles the queue: queued jobs get a worker, and leases whose
// job finished are released. It is idempotent, so a failed pass simply retries
// on the next tick.
func (m *Manager) pollOnce(ctx context.Context) {
	leases, err := m.fleet.ListLeases(ctx, false)
	if err != nil {
		m.log.Warn("poll leases", "error", err)
	}
	active := make(map[int64]struct{}, len(leases))
	for _, lease := range leases {
		if jobID, err := strconv.ParseInt(lease.Annotations["job"], 10, 64); err == nil {
			active[jobID] = struct{}{}
		}
	}

	jobs, err := m.gitea.QueuedJobs(ctx, m.cfg.Repo)
	if err != nil {
		m.log.Warn("poll queued jobs", "error", err)
	}
	for _, job := range jobs {
		if !labelsMatch(job.Labels, m.cfg.Labels) {
			continue
		}
		if _, held := active[job.ID]; held {
			// A worker already exists or its claim is pending; minting another
			// registration token would only churn Gitea runners.
			continue
		}
		if _, err := m.provisionJob(ctx, job.ID, job.RunID, job.Labels); err != nil {
			if isQuotaExceeded(err) {
				m.log.Debug("worker quota full; deferring queued jobs", "job", job.ID)
				break
			}
			m.log.Warn("poll provision", "job", job.ID, "error", err)
		}
	}

	candidates := make([]Lease, 0, len(leases))
	for _, lease := range leases {
		jobID, err := strconv.ParseInt(lease.Annotations["job"], 10, 64)
		if err != nil || jobID <= 0 {
			continue
		}
		runID, err := strconv.ParseInt(lease.Annotations["run"], 10, 64)
		if err == nil && runID > 0 {
			status, statusErr := m.gitea.JobStatus(ctx, m.cfg.Repo, runID, jobID)
			if statusErr != nil {
				m.log.Warn("poll job status", "job", jobID, "run", runID, "error", statusErr)
				continue
			}
			if terminalJobStatus(status) {
				if err := m.fleet.ReleaseLease(ctx, lease.ID); err != nil {
					m.log.Warn("poll release", "lease", lease.ID, "error", err)
					continue
				}
				m.forgetClaims(lease.Instance)
				m.log.Info("lease released after job finished", "job", jobID, "lease", lease.ID, "status", status)
				continue
			}
		}
		// The annotated job is not terminal yet. It may still be waiting for a
		// worker, or the worker may have been handed a different queued job
		// (Gitea assigns repo-scoped runners to any matching job) and exited.
		if m.hasPendingClaim(lease.Instance) {
			m.resetAbsent(lease.Instance)
			continue
		}
		candidates = append(candidates, lease)
	}

	if len(candidates) == 0 {
		return
	}
	runners, err := m.gitea.Runners(ctx, m.cfg.Repo)
	if err != nil {
		m.log.Warn("poll runners", "error", err)
		return
	}
	for _, lease := range candidates {
		if _, present := runners[lease.Instance]; present {
			m.resetAbsent(lease.Instance)
			continue
		}
		if m.noteAbsent(lease.Instance) < 2 {
			continue
		}
		if err := m.fleet.ReleaseLease(ctx, lease.ID); err != nil {
			m.log.Warn("poll release", "lease", lease.ID, "error", err)
			continue
		}
		m.forgetClaims(lease.Instance)
		m.log.Info("lease released after worker exited", "lease", lease.ID, "instance", lease.Instance, "job", lease.Annotations["job"])
	}
}

func isQuotaExceeded(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()

	return strings.Contains(message, "lease_quota_exceeded") || strings.Contains(message, "429 Too Many Requests")
}

// RunPoller drives pollOnce until the context is cancelled.
func (m *Manager) RunPoller(ctx context.Context) {
	if m.cfg.PollInterval <= 0 {
		return
	}
	ticker := time.NewTicker(m.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.pollOnce(ctx)
		}
	}
}

func (m *Manager) handleClaim(w http.ResponseWriter, r *http.Request) {
	if m.cfg.ClaimSecret != "" && !hmac.Equal([]byte(r.Header.Get("X-Claim-Secret")), []byte(m.cfg.ClaimSecret)) {
		writeError(w, http.StatusUnauthorized, "invalid claim secret")
		return
	}
	instance := strings.TrimSpace(r.URL.Query().Get("instance"))
	if instance == "" {
		instance = strings.TrimSpace(r.Header.Get("X-Instance"))
	}
	if instance == "" {
		writeError(w, http.StatusBadRequest, "instance is required")
		return
	}

	m.mu.Lock()
	claim, ok := m.claims[instance]
	if ok {
		delete(m.claims, instance)
		delete(m.absent, instance)
	}
	m.mu.Unlock()

	if !ok || m.now().After(claim.Expires) {
		writeError(w, http.StatusNotFound, "no pending claim")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"gitea_url": claim.GiteaURL, "token": claim.Token, "labels": claim.Labels,
		"instance": instance,
	})
}

func (m *Manager) forgetClaims(instance string) {
	m.mu.Lock()
	delete(m.claims, instance)
	delete(m.absent, instance)
	m.mu.Unlock()
}

func (m *Manager) hasPendingClaim(instance string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.claims[instance]

	return ok
}

func (m *Manager) resetAbsent(instance string) {
	m.mu.Lock()
	delete(m.absent, instance)
	m.mu.Unlock()
}

func (m *Manager) noteAbsent(instance string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.absent[instance]++

	return m.absent[instance]
}

func (m *Manager) claimTTL() time.Duration {
	if m.cfg.ClaimTTL > 0 {
		return m.cfg.ClaimTTL
	}

	return 30 * time.Minute
}

func (m *Manager) validSignature(header http.Header, body []byte) bool {
	secret := []byte(m.cfg.WebhookSecret)
	if len(secret) == 0 {
		// Refuse to run open: an unsigned webhook can spend cluster resources.
		return false
	}
	signature := strings.TrimSpace(header.Get("X-Gitea-Signature"))
	if signature == "" {
		signature = strings.TrimPrefix(strings.TrimSpace(header.Get("X-Hub-Signature-256")), "sha256=")
	}
	raw, err := hex.DecodeString(signature)
	if err != nil || len(raw) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)

	return hmac.Equal(raw, mac.Sum(nil))
}

func labelsMatch(job, configured []string) bool {
	if len(configured) == 0 {
		return true
	}
	for _, want := range configured {
		for _, have := range job {
			if strings.EqualFold(strings.TrimSpace(have), strings.TrimSpace(want)) {
				return true
			}
		}
	}

	return false
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": message})
}

func htmlEscape(value string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

	return replacer.Replace(value)
}

// lookupEnv reads the first non-empty key. The plugin config.env uses the
// manifest's template names, which are lowercase, while an operator exporting
// variables by hand tends to use uppercase.
func lookupEnv(keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}

	return ""
}

// LoadConfig builds the configuration from the environment.
func LoadConfig() (Config, error) {
	cfg := Config{
		Addr:          lookupEnv("RUNNER_MANAGER_ADDR", "runner_manager_addr"),
		FleetURL:      lookupEnv("FLEET_URL", "fleet_url"),
		FleetToken:    lookupEnv("FLEET_TOKEN", "fleet_token"),
		PluginID:      lookupEnv("FLEET_PLUGIN_ID", "fleet_plugin_id"),
		GiteaURL:      lookupEnv("GITEA_URL", "gitea_url"),
		GiteaToken:    lookupEnv("GITEA_TOKEN", "gitea_token"),
		Repo:          lookupEnv("GITEA_REPO", "gitea_repo"),
		WorkerImage:   lookupEnv("WORKER_IMAGE", "worker_image"),
		ClaimSecret:   lookupEnv("CLAIM_SECRET", "claim_secret"),
		WebhookSecret: lookupEnv("WEBHOOK_SECRET", "webhook_secret"),
	}
	cfg.Labels = splitList(lookupEnv("RUNNER_LABELS", "runner_labels"))
	if cfg.Addr == "" {
		cfg.Addr = "0.0.0.0:8090"
	}
	if cfg.PluginID == "" {
		cfg.PluginID = "runner-manager"
	}
	if ttl, err := strconv.Atoi(lookupEnv("LEASE_TTL_SECONDS", "lease_ttl_seconds")); err == nil {
		cfg.LeaseTTL = ttl
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = 1800
	}
	if claim, err := time.ParseDuration(lookupEnv("CLAIM_TTL", "claim_ttl")); err == nil {
		cfg.ClaimTTL = claim
	}
	workerCPU, err := positiveIntEnv("worker_cpu", 6, "WORKER_CPU", "worker_cpu")
	if err != nil {
		return Config{}, err
	}
	workerMemory, err := positiveIntEnv("worker_memory_mb", 6144, "WORKER_MEMORY_MB", "worker_memory_mb")
	if err != nil {
		return Config{}, err
	}
	workerDisk, err := positiveIntEnv("worker_disk_gb", 40, "WORKER_DISK_GB", "worker_disk_gb")
	if err != nil {
		return Config{}, err
	}
	cfg.WorkerCPU, cfg.WorkerMemoryMB, cfg.WorkerDiskGB = workerCPU, workerMemory, workerDisk
	cfg.PollInterval = 15 * time.Second
	if raw := lookupEnv("POLL_INTERVAL", "poll_interval"); raw != "" {
		if interval, err := time.ParseDuration(raw); err == nil {
			cfg.PollInterval = interval
		}
	}

	missing := make([]string, 0, 4)
	for name, value := range map[string]string{
		"fleet_url": cfg.FleetURL, "fleet_token": cfg.FleetToken,
		"gitea_url": cfg.GiteaURL, "gitea_token": cfg.GiteaToken,
		"gitea_repo": cfg.Repo, "worker_image": cfg.WorkerImage,
		"webhook_secret": cfg.WebhookSecret,
	} {
		if value == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing configuration: %s", strings.Join(missing, ", "))
	}

	return cfg, nil
}

// positiveIntEnv parses a positive integer setting, falling back to def when
// the variable is absent. An explicitly invalid value is a startup error so a
// typo cannot silently create undersized workers.
func positiveIntEnv(label string, def int, keys ...string) (int, error) {
	raw := strings.TrimSpace(lookupEnv(keys...))
	if raw == "" {
		return def, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", label, raw)
	}

	return value, nil
}

func splitList(value string) []string {
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}

	return out
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := LoadConfig()
	if err != nil {
		log.Error("configuration", "error", err)
		os.Exit(1)
	}

	manager := NewManager(cfg, log)
	server := &http.Server{
		Addr:              cfg.Addr,
		Handler:           manager.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	if cfg.PollInterval > 0 {
		go manager.RunPoller(context.Background())
	}
	log.Info("runner manager listening", "address", cfg.Addr, "repo", cfg.Repo,
		"labels", cfg.Labels, "poll_interval", cfg.PollInterval.String())
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
