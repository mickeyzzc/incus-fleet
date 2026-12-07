package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestParseSamples(t *testing.T) {
	text := `# HELP gitea_runner_info Runner metadata.
# TYPE gitea_runner_info gauge
gitea_runner_info{name="fleet-runner",version="v6.2.0"} 1
gitea_runner_state{state="idle"} 1
gitea_runner_state{state="busy"} 0
gitea_runner_job_total{status="success"} 3
gitea_runner_job_total{status="failure"} 1
gitea_runner_capacity 2
gitea_runner_uptime_seconds 1234.5
`
	samples := parseSamples(text)
	if len(samples) != 7 {
		t.Fatalf("got %d samples, want 7: %#v", len(samples), samples)
	}
	if samples[0].Name != "gitea_runner_info" || samples[0].Labels["name"] != "fleet-runner" {
		t.Fatalf("unexpected first sample: %#v", samples[0])
	}
	if samples[2].Labels["state"] != "busy" || samples[2].Value != 0 {
		t.Fatalf("unexpected state sample: %#v", samples[2])
	}
}

func TestLoadEnvFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.env")
	body := "gitea_url='http://gitea.example.com:3000'\nrunner_name=fleet-runner\nempty=\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	env := loadEnvFile(path)
	if env["gitea_url"] != "http://gitea.example.com:3000" {
		t.Fatalf("gitea_url = %q", env["gitea_url"])
	}
	if env["runner_name"] != "fleet-runner" {
		t.Fatalf("runner_name = %q", env["runner_name"])
	}
	if _, ok := env["empty"]; !ok {
		t.Fatal("empty value was dropped")
	}
}

func TestCollectHealthy(t *testing.T) {
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		case "/metrics":
			_, _ = w.Write([]byte(`gitea_runner_info{name="fleet-runner",version="v6.2.0"} 1
gitea_runner_state{state="idle"} 1
gitea_runner_capacity 2
gitea_runner_job_running 0
gitea_runner_uptime_seconds 99
gitea_runner_job_total{status="success"} 4
`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer metrics.Close()

	home := t.TempDir()
	reg := `{"id":1,"uuid":"u","name":"fleet-runner","address":"http://gitea.example.com:3000","labels":["linux-amd64:host"]}`
	if err := os.WriteFile(filepath.Join(home, ".runner"), []byte(reg), 0o600); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(home, "config.env")
	if err := os.WriteFile(envPath, []byte("gitea_url='http://gitea.example.com:3000'\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	snap := collect(config{RunnerHome: home, MetricsURL: metrics.URL, ConfigFile: envPath})
	if !snap.OK {
		t.Fatalf("snapshot not OK: %+v", snap)
	}
	if snap.Runner != "fleet-runner" || snap.Version != "v6.2.0" || snap.State != "idle" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if snap.Capacity != 2 || snap.Uptime != 99 || snap.Jobs["success"] != 4 {
		t.Fatalf("unexpected metrics: %+v", snap)
	}
	if len(snap.Labels) != 1 || snap.Labels[0] != "linux-amd64:host" {
		t.Fatalf("unexpected labels: %+v", snap.Labels)
	}
}

func TestCollectNotReady(t *testing.T) {
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "polling failed", http.StatusServiceUnavailable)
	}))
	defer metrics.Close()

	snap := collect(config{RunnerHome: t.TempDir(), MetricsURL: metrics.URL, ConfigFile: filepath.Join(t.TempDir(), "missing")})
	if snap.OK {
		t.Fatal("snapshot should not be OK")
	}
	if snap.ReadyCode != http.StatusServiceUnavailable {
		t.Fatalf("ready code = %d", snap.ReadyCode)
	}
	if snap.Reason == "" {
		t.Fatal("expected a reason")
	}
}
