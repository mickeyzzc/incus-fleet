// Command gitea-runner-status is the small status sidecar shipped with the
// incus-fleet gitea-runner plugin image. It exposes:
//
//	GET /healthz    plugin health endpoint used by incus-fleet
//	GET /readyz     alias of /healthz
//	GET /metrics    proxy of the runner's Prometheus endpoint (loopback only)
//	GET /api/status JSON view of the same data
//	GET /           a human-readable status page
//
// The sidecar never exposes the registration token from .runner: it only
// surfaces the runner name, labels, address and registration timestamp.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const sidecarVersion = "0.1.0"

type config struct {
	Addr        string
	RunnerHome  string
	MetricsURL  string
	ConfigFile  string
	ServiceName string
}

func main() {
	cfg := config{
		Addr:        env("STATUS_ADDR", ":8080"),
		RunnerHome:  env("RUNNER_HOME", "/var/lib/gitea-runner"),
		MetricsURL:  strings.TrimRight(env("RUNNER_METRICS", "http://127.0.0.1:9101"), "/"),
		ConfigFile:  env("FLEET_CONFIG", "/etc/fleet-plugin/config.env"),
		ServiceName: env("RUNNER_SERVICE", "gitea-runner.service"),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { handleHealth(w, cfg) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) { handleHealth(w, cfg) })
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) { handleStatusJSON(w, cfg) })
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) { handleMetrics(w, cfg) })
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		handlePage(w, cfg)
	})

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           logRequests(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
	}
	log.Printf("gitea-runner-status %s listening on %s (runner home %s, metrics %s)", sidecarVersion, cfg.Addr, cfg.RunnerHome, cfg.MetricsURL)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if r.URL.Path != "/metrics" {
			log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
		}
	})
}

// snapshot is everything the sidecar knows about the runner at one instant.
type snapshot struct {
	OK           bool               `json:"ok"`
	Reason       string             `json:"reason,omitempty"`
	Runner       string             `json:"runner"`
	Labels       []string           `json:"labels"`
	Gitea        string             `json:"gitea,omitempty"`
	Version      string             `json:"version,omitempty"`
	State        string             `json:"state,omitempty"`
	Capacity     float64            `json:"capacity"`
	Running      float64            `json:"running"`
	Uptime       float64            `json:"uptime_seconds"`
	Jobs         map[string]float64 `json:"jobs_total,omitempty"`
	RegisteredAt string             `json:"registered_at,omitempty"`
	ReadyCode    int                `json:"ready_code"`
	Generated    time.Time          `json:"generated_at"`
}

type registration struct {
	Name    string   `json:"name"`
	Address string   `json:"address"`
	Labels  []string `json:"labels"`
	UUID    string   `json:"uuid"`
}

func collect(cfg config) snapshot {
	snap := snapshot{Generated: time.Now(), Jobs: map[string]float64{}}

	envFile := loadEnvFile(cfg.ConfigFile)
	snap.Gitea = envFile["gitea_url"]

	if reg, mod, err := loadRegistration(cfg.RunnerHome); err == nil {
		snap.Runner = reg.Name
		snap.Labels = reg.Labels
		if snap.Gitea == "" {
			snap.Gitea = reg.Address
		}
		if !mod.IsZero() {
			snap.RegisteredAt = mod.Local().Format("2006-01-02 15:04:05")
		}
	}

	code, body, err := probe(cfg.MetricsURL + "/readyz")
	snap.ReadyCode = code
	if err != nil {
		snap.Reason = "runner readiness endpoint unreachable: " + err.Error()
		return snap
	}
	if code != http.StatusOK {
		snap.Reason = "runner not ready: " + strings.TrimSpace(body)
		if strings.TrimSpace(body) == "" {
			snap.Reason = fmt.Sprintf("runner not ready (HTTP %d)", code)
		}
		return snap
	}

	_, metricsBody, err := probe(cfg.MetricsURL + "/metrics")
	if err != nil {
		snap.Reason = "runner metrics endpoint unreachable: " + err.Error()
		return snap
	}
	for _, s := range parseSamples(metricsBody) {
		switch s.Name {
		case "gitea_runner_info":
			if snap.Runner == "" {
				snap.Runner = s.Labels["name"]
			}
			snap.Version = s.Labels["version"]
		case "gitea_runner_state":
			if s.Value == 1 {
				snap.State = s.Labels["state"]
			}
		case "gitea_runner_capacity":
			snap.Capacity = s.Value
		case "gitea_runner_job_running":
			snap.Running = s.Value
		case "gitea_runner_uptime_seconds":
			snap.Uptime = s.Value
		case "gitea_runner_job_total":
			if status := s.Labels["status"]; status != "" {
				snap.Jobs[status] += s.Value
			}
		}
	}
	if snap.Runner == "" {
		snap.Runner = "unregistered"
	}
	snap.OK = true
	return snap
}

func handleHealth(w http.ResponseWriter, cfg config) {
	snap := collect(cfg)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if !snap.OK {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":     "degraded",
			"reason":     snap.Reason,
			"runner":     snap.Runner,
			"ready_code": snap.ReadyCode,
		})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":   "ok",
		"runner":   snap.Runner,
		"labels":   snap.Labels,
		"version":  snap.Version,
		"state":    snap.State,
		"capacity": snap.Capacity,
		"running":  snap.Running,
		"gitea":    snap.Gitea,
	})
}

func handleStatusJSON(w http.ResponseWriter, cfg config) {
	snap := collect(cfg)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(snap)
}

func handleMetrics(w http.ResponseWriter, cfg config) {
	code, body, err := probe(cfg.MetricsURL + "/metrics")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}

func handlePage(w http.ResponseWriter, cfg config) {
	snap := collect(cfg)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := pageTemplate.Execute(w, pageData{Snap: snap, SidecarVersion: sidecarVersion}); err != nil {
		log.Printf("render status page: %v", err)
	}
}

type pageData struct {
	Snap           snapshot
	SidecarVersion string
}

func probe(url string) (int, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(body), nil
}

func loadRegistration(home string) (registration, time.Time, error) {
	var reg registration
	path := home + "/.runner"
	fi, err := os.Stat(path)
	if err != nil {
		return reg, time.Time{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return reg, time.Time{}, err
	}
	if err := json.Unmarshal(raw, &reg); err != nil {
		return reg, time.Time{}, err
	}
	return reg, fi.ModTime(), nil
}

var envLineRE = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)=(.*)$`)

func loadEnvFile(path string) map[string]string {
	out := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := envLineRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		value := strings.TrimSpace(m[2])
		if len(value) >= 2 {
			if (value[0] == '\'' && value[len(value)-1] == '\'') || (value[0] == '"' && value[len(value)-1] == '"') {
				value = value[1 : len(value)-1]
			}
		}
		out[m[1]] = value
	}
	return out
}

type sample struct {
	Name   string
	Labels map[string]string
	Value  float64
}

var labelRE = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)="((?:[^"\\]|\\.)*)"`)

// parseSamples reads the Prometheus text exposition format just far enough to
// pull the fields this page needs. Unknown lines are ignored.
func parseSamples(text string) []sample {
	var out []sample
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		space := strings.LastIndexByte(line, ' ')
		if space <= 0 {
			continue
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(line[space+1:]), 64)
		if err != nil {
			continue
		}
		head := strings.TrimSpace(line[:space])
		name := head
		labels := map[string]string{}
		if brace := strings.IndexByte(head, '{'); brace >= 0 {
			name = head[:brace]
			for _, m := range labelRE.FindAllStringSubmatch(head[brace:], -1) {
				labels[m[1]] = m[2]
			}
		}
		if name == "" {
			continue
		}
		out = append(out, sample{Name: name, Labels: labels, Value: value})
	}
	return out
}

func sortedStatuses(jobs map[string]float64) []string {
	keys := make([]string, 0, len(jobs))
	for k := range jobs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func duration(seconds float64) string {
	if seconds <= 0 {
		return "—"
	}
	d := time.Duration(seconds) * time.Second
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
}

var pageTemplate = template.Must(template.New("page").Funcs(template.FuncMap{
	"dur":      duration,
	"statuses": sortedStatuses,
}).Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="15">
<title>{{if .Snap.OK}}OK{{else}}DEGRADED{{end}} · Gitea Runner</title>
<style>
  :root { color-scheme: dark; }
  * { box-sizing: border-box; }
  body { margin: 0; min-height: 100vh; font: 15px/1.5 -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
         background: radial-gradient(1200px 600px at 10% -10%, #123a2e 0%, transparent 55%), #0b1120; color: #e2e8f0; }
  .wrap { max-width: 1080px; margin: 0 auto; padding: 40px 24px 56px; }
  .brand { display: flex; align-items: center; gap: 12px; color: #94a3b8; font-size: 13px; letter-spacing: .08em; text-transform: uppercase; }
  .brand b { color: #e2e8f0; letter-spacing: .02em; }
  h1 { font-size: 30px; margin: 18px 0 4px; letter-spacing: -0.02em; }
  .sub { color: #94a3b8; margin: 0 0 28px; }
  .banner { display: flex; gap: 16px; align-items: center; padding: 20px 24px; border-radius: 16px;
            background: linear-gradient(135deg, rgba(16,185,129,.16), rgba(15,23,42,.4)); border: 1px solid rgba(16,185,129,.35); }
  .banner.bad { background: linear-gradient(135deg, rgba(239,68,68,.16), rgba(15,23,42,.4)); border-color: rgba(239,68,68,.4); }
  .dot { width: 14px; height: 14px; border-radius: 50%; background: #10b981; box-shadow: 0 0 0 6px rgba(16,185,129,.18); flex: none; }
  .bad .dot { background: #ef4444; box-shadow: 0 0 0 6px rgba(239,68,68,.18); }
  .banner h2 { margin: 0; font-size: 19px; }
  .banner p { margin: 2px 0 0; color: #94a3b8; font-size: 13px; }
  .grid { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 14px; margin: 22px 0; }
  .card { background: rgba(15,23,42,.72); border: 1px solid rgba(148,163,184,.16); border-radius: 14px; padding: 16px 18px; }
  .card .k { color: #94a3b8; font-size: 12px; text-transform: uppercase; letter-spacing: .07em; }
  .card .v { font-size: 24px; font-weight: 650; margin-top: 6px; }
  .card .v small { font-size: 13px; color: #94a3b8; font-weight: 400; }
  .panel { background: rgba(15,23,42,.72); border: 1px solid rgba(148,163,184,.16); border-radius: 16px; padding: 8px 22px; }
  table { width: 100%; border-collapse: collapse; }
  td { padding: 11px 0; border-bottom: 1px solid rgba(148,163,184,.1); vertical-align: top; }
  tr:last-child td { border-bottom: 0; }
  td.k { color: #94a3b8; width: 190px; }
  code { font: 13px ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; color: #bae6fd; word-break: break-all; }
  .chip { display: inline-block; padding: 2px 9px; margin: 2px 4px 2px 0; border-radius: 999px; background: rgba(56,189,248,.12);
          border: 1px solid rgba(56,189,248,.3); color: #7dd3fc; font: 12px ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
  .jobs { display: flex; gap: 10px; flex-wrap: wrap; }
  .job { font-size: 13px; color: #cbd5e1; background: rgba(148,163,184,.08); border-radius: 8px; padding: 6px 10px; }
  .job b { color: #fff; }
  footer { margin-top: 26px; color: #64748b; font-size: 12px; display: flex; justify-content: space-between; gap: 16px; flex-wrap: wrap; }
  a { color: #7dd3fc; }
  @media (max-width: 760px) { .grid { grid-template-columns: repeat(2, minmax(0, 1fr)); } td.k { width: 120px; } }
</style>
</head>
<body>
<div class="wrap">
  <div class="brand"><b>incus-fleet</b><span>·</span><span>managed Gitea Actions runner</span></div>
  <h1>Gitea Runner</h1>
  <p class="sub">Host-mode runner inside an Incus cluster. Health, capacity and job counters come from the runner's own metrics endpoint.</p>

  <div class="banner {{if not .Snap.OK}}bad{{end}}">
    <span class="dot"></span>
    <div>
      <h2>{{if .Snap.OK}}{{if eq .Snap.State "busy"}}Running a job{{else}}Ready for jobs{{end}}{{else}}Runner unavailable{{end}}</h2>
      <p>{{if .Snap.OK}}{{.Snap.Runner}} · {{if .Snap.State}}{{.Snap.State}}{{else}}registered{{end}}{{else}}{{.Snap.Reason}}{{end}}</p>
    </div>
  </div>

  <div class="grid">
    <div class="card"><div class="k">Running</div><div class="v">{{printf "%.0f" .Snap.Running}} <small>/ {{printf "%.0f" .Snap.Capacity}} slots</small></div></div>
    <div class="card"><div class="k">Uptime</div><div class="v">{{dur .Snap.Uptime}}</div></div>
    <div class="card"><div class="k">Jobs finished</div><div class="v">{{range $k := statuses .Snap.Jobs}}{{index $.Snap.Jobs $k}} <small>{{$k}}</small> {{end}}</div></div>
    <div class="card"><div class="k">Runner version</div><div class="v">{{if .Snap.Version}}{{.Snap.Version}}{{else}}—{{end}}</div></div>
  </div>

  <div class="panel">
    <table>
      <tr><td class="k">Runner name</td><td><code>{{.Snap.Runner}}</code></td></tr>
      <tr><td class="k">Labels</td><td>{{range .Snap.Labels}}<span class="chip">{{.}}</span>{{else}}<span class="chip">none</span>{{end}}</td></tr>
      <tr><td class="k">Gitea instance</td><td>{{if .Snap.Gitea}}<code>{{.Snap.Gitea}}</code>{{else}}—{{end}}</td></tr>
      <tr><td class="k">Registered</td><td>{{if .Snap.RegisteredAt}}{{.Snap.RegisteredAt}}{{else}}—{{end}}</td></tr>
      <tr><td class="k">Readiness</td><td>{{.Snap.ReadyCode}}</td></tr>
      <tr><td class="k">Job counters</td><td><div class="jobs">{{range $k := statuses .Snap.Jobs}}<span class="job">{{$k}} <b>{{index $.Snap.Jobs $k}}</b></span>{{else}}<span class="job">no jobs yet</span>{{end}}</div></td></tr>
    </table>
  </div>

  <footer>
    <span>incus-fleet plugin · status sidecar {{.SidecarVersion}} · refreshes every 15s</span>
    <span>{{if .Snap.Gitea}}<a href="{{.Snap.Gitea}}/admin/actions/runners">Open runner list in Gitea</a>{{end}}</span>
  </footer>
</div>
</body>
</html>`))
