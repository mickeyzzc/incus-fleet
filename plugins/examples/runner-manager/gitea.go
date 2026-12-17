package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// GiteaClient mints repository-scoped runner registration tokens. A repo token
// can only serve one repository, so a compromised manager cannot register a
// runner for anything else.
type GiteaClient struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// RegistrationToken asks Gitea for a fresh token. Tokens expire after an hour;
// the manager mints one per job and never stores it beyond the claim window.
func (c *GiteaClient) RegistrationToken(ctx context.Context, repo string) (string, error) {
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/actions/runners/registration-token",
		strings.TrimRight(c.BaseURL, "/"), escapeRepo(repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "token "+c.Token)
	req.Header.Set("Accept", "application/json")
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", responseError(resp)
	}
	var payload struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode registration token: %w", err)
	}
	if strings.TrimSpace(payload.Token) == "" {
		return "", fmt.Errorf("gitea returned an empty registration token")
	}

	return payload.Token, nil
}

// escapeRepo escapes each path segment but keeps the owner/repo separator.
func escapeRepo(repo string) string {
	parts := strings.Split(strings.Trim(repo, "/"), "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}

	return strings.Join(parts, "/")
}

// Job is one Gitea Actions job as the poller sees it.
type Job struct {
	ID     int64
	RunID  int64
	Status string
	Labels []string
}

// terminalJobStatuses are the statuses after which a worker is no longer
// needed. A missing job counts as terminal too.
func terminalJobStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "success", "failure", "cancelled", "canceled", "skipped", "completed", "missing":
		return true
	default:
		return false
	}
}

// QueuedJobs lists queued jobs across the repository's queued runs. Gitea's
// webhook delivery refuses private LAN addresses in the default configuration
// (ALLOWED_HOST_LIST), so polling is the supported path for an internal
// manager and the webhook stays as the low-latency fast path.
func (c *GiteaClient) QueuedJobs(ctx context.Context, repo string) ([]Job, error) {
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/actions/runs?status=queued&limit=20",
		strings.TrimRight(c.BaseURL, "/"), escapeRepo(repo))
	var payload struct {
		WorkflowRuns []struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
		} `json:"workflow_runs"`
	}
	if err := c.getJSON(ctx, endpoint, &payload); err != nil {
		return nil, err
	}

	out := make([]Job, 0)
	for _, run := range payload.WorkflowRuns {
		jobs, err := c.runJobs(ctx, repo, run.ID)
		if err != nil {
			return nil, err
		}
		for _, job := range jobs {
			if strings.EqualFold(job.Status, "queued") || strings.EqualFold(job.Status, "waiting") {
				out = append(out, job)
			}
		}
	}
	// Gitea assigns queued jobs to matching runners oldest first. Keeping the
	// same order makes a worker created for the oldest queued job line up with
	// the job Gitea actually hands to it, which matters when the budget allows
	// only one worker and several jobs are queued.
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })

	return out, nil
}

// Runners returns the repository's registered runner names. Ephemeral workers
// vanish from this list as soon as their single job ends, which lets the poller
// release a lease whose annotated job is not the one the worker actually ran.
func (c *GiteaClient) Runners(ctx context.Context, repo string) (map[string]struct{}, error) {
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/actions/runners",
		strings.TrimRight(c.BaseURL, "/"), escapeRepo(repo))
	var payload struct {
		Runners []struct {
			Name string `json:"name"`
		} `json:"runners"`
	}
	if err := c.getJSON(ctx, endpoint, &payload); err != nil {
		return nil, err
	}
	names := make(map[string]struct{}, len(payload.Runners))
	for _, runner := range payload.Runners {
		if name := strings.TrimSpace(runner.Name); name != "" {
			names[name] = struct{}{}
		}
	}

	return names, nil
}

// JobStatus returns the current status of one job. A job that no longer
// exists reports "missing", which callers treat as terminal.
func (c *GiteaClient) JobStatus(ctx context.Context, repo string, runID, jobID int64) (string, error) {
	jobs, err := c.runJobs(ctx, repo, runID)
	if err != nil {
		return "", err
	}
	for _, job := range jobs {
		if job.ID == jobID {
			return job.Status, nil
		}
	}

	return "missing", nil
}

func (c *GiteaClient) runJobs(ctx context.Context, repo string, runID int64) ([]Job, error) {
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/actions/runs/%d/jobs",
		strings.TrimRight(c.BaseURL, "/"), escapeRepo(repo), runID)
	var payload struct {
		Jobs []struct {
			ID     int64    `json:"id"`
			Status string   `json:"status"`
			Labels []string `json:"labels"`
		} `json:"jobs"`
	}
	if err := c.getJSON(ctx, endpoint, &payload); err != nil {
		return nil, err
	}
	out := make([]Job, 0, len(payload.Jobs))
	for _, job := range payload.Jobs {
		out = append(out, Job{ID: job.ID, RunID: runID, Status: job.Status, Labels: job.Labels})
	}

	return out, nil
}

func (c *GiteaClient) getJSON(ctx context.Context, endpoint string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+c.Token)
	req.Header.Set("Accept", "application/json")
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}

	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(into)
}
