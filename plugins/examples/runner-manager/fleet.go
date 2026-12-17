package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// LeaseRequest mirrors the fleet lease API request body.
type LeaseRequest struct {
	Image          string            `json:"image"`
	CPU            int               `json:"cpu,omitempty"`
	MemoryMB       int               `json:"memory_mb,omitempty"`
	RootDiskSize   string            `json:"root_disk_size,omitempty"`
	TTLSeconds     int               `json:"ttl_seconds"`
	Purpose        string            `json:"purpose,omitempty"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
	Annotations    map[string]string `json:"annotations,omitempty"`
}

// Lease is one lease as fleet reports it.
type Lease struct {
	ID          string            `json:"id"`
	PluginID    string            `json:"plugin_id"`
	Instance    string            `json:"instance"`
	State       string            `json:"state"`
	Purpose     string            `json:"purpose"`
	Image       string            `json:"image"`
	CPU         int               `json:"cpu"`
	MemoryMB    int               `json:"memory_mb"`
	ExpiresAt   string            `json:"expires_at"`
	Annotations map[string]string `json:"annotations"`
}

// FleetClient talks to the lease API with the plugin token.
type FleetClient struct {
	BaseURL string
	Token   string
	Plugin  string
	HTTP    *http.Client
}

// CreateLease asks fleet for one disposable worker.
func (c *FleetClient) CreateLease(ctx context.Context, req LeaseRequest) (*Lease, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/api/v1/plugins/%s/leases", c.BaseURL, url.PathEscape(c.Plugin))
	resp, err := c.do(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		return nil, responseError(resp)
	}
	var lease Lease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&lease); err != nil {
		return nil, fmt.Errorf("decode lease: %w", err)
	}

	return &lease, nil
}

// ListLeases returns the plugin's leases. Released rows are opt-in.
func (c *FleetClient) ListLeases(ctx context.Context, includeReleased bool) ([]Lease, error) {
	endpoint := fmt.Sprintf("%s/api/v1/plugins/%s/leases?include_released=%s",
		c.BaseURL, url.PathEscape(c.Plugin), strconv.FormatBool(includeReleased))
	resp, err := c.do(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, responseError(resp)
	}
	var payload struct {
		Leases []Lease `json:"leases"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode leases: %w", err)
	}

	return payload.Leases, nil
}

// ReleaseLease deletes a worker and returns its budget.
func (c *FleetClient) ReleaseLease(ctx context.Context, id string) error {
	endpoint := fmt.Sprintf("%s/api/v1/plugins/%s/leases/%s",
		c.BaseURL, url.PathEscape(c.Plugin), url.PathEscape(id))
	resp, err := c.do(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		return responseError(resp)
	}

	return nil
}

func (c *FleetClient) do(ctx context.Context, method, endpoint string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}

	return client.Do(req)
}

func responseError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	message := strings.TrimSpace(string(raw))
	if message == "" {
		message = resp.Status
	}

	return fmt.Errorf("%s: %s", resp.Status, message)
}
