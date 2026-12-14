package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
