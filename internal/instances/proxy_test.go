package instances

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/mickeyzzc/incus-fleet/internal/testutil/incusfake"
)

func TestParseProxyEndpoint(t *testing.T) {
	cases := []struct {
		value string
		proto string
		host  string
		port  int
		ok    bool
	}{
		{value: "tcp:192.0.2.10:18080", proto: "tcp", host: "192.0.2.10", port: 18080, ok: true},
		{value: "udp:[2001:db8::1]:5353", proto: "udp", host: "2001:db8::1", port: 5353, ok: true},
		{value: "http:192.0.2.10:80"},
		{value: "tcp:192.0.2.10"},
		{value: "tcp::80"},
		{value: "tcp:192.0.2.10:0"},
		{value: "tcp:192.0.2.10:65536"},
		{value: "tcp:192.0.2.10:notaport"},
	}
	for _, tc := range cases {
		got, err := parseProxyEndpoint("listen", tc.value)
		if !tc.ok {
			if err == nil {
				t.Fatalf("parseProxyEndpoint(%q) expected error", tc.value)
			}
			continue
		}
		if err != nil {
			t.Fatalf("parseProxyEndpoint(%q) error = %v", tc.value, err)
		}
		if got.proto != tc.proto || got.host != tc.host || got.port != tc.port {
			t.Fatalf("parseProxyEndpoint(%q) = %#v", tc.value, got)
		}
	}
}

func TestValidateProxyListenOwnership(t *testing.T) {
	srv := &incusfake.Server{
		Clustered: true,
		Members: []api.ClusterMember{
			{ServerName: "node-a", Status: "Online", URL: "https://192.0.2.10:8443"},
			{ServerName: "node-b", Status: "Online", URL: "https://198.51.100.20:8443"},
		},
	}
	inst := manageInstance("web")
	inst.Location = "node-a"
	srv.Instance = inst
	svc := newTestService(t, map[string]*incusfake.Server{"c1": srv})

	client, err := svc.client("c1")
	if err != nil {
		t.Fatalf("client() error = %v", err)
	}

	valid := []string{
		"tcp:192.0.2.10:18080",
		"udp:192.0.2.10:15353",
		"tcp:127.0.0.1:18081",
	}
	for _, listen := range valid {
		if err := svc.validateProxyListen(client, "c1", inst, "px", listen); err != nil {
			t.Fatalf("validateProxyListen(%q) error = %v", listen, err)
		}
	}

	invalid := []struct {
		listen string
		want   string
	}{
		{listen: "tcp:0.0.0.0:18080", want: "explicitly"},
		{listen: "tcp:[::]:18080", want: "explicitly"},
		{listen: "tcp:192.0.2.10:8080", want: "reserved"},
		{listen: "tcp:192.0.2.10:22", want: "reserved"},
		{listen: "tcp:198.51.100.99:18080", want: "not owned"},
		{listen: "tcp:node-a:18080", want: "IP address"},
	}
	for _, tc := range invalid {
		err := svc.validateProxyListen(client, "c1", inst, "px", tc.listen)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("validateProxyListen(%q) error = %v, want %q", tc.listen, err, tc.want)
		}
	}

	// The member URL of another member is not interchangeable.
	other := manageInstance("db")
	other.Location = "node-b"
	if err := svc.validateProxyListen(client, "c1", other, "px", "tcp:192.0.2.10:18080"); err == nil || !strings.Contains(err.Error(), "not owned") {
		t.Fatalf("cross-member listen error = %v", err)
	}
}

func TestValidateProxyListenAllowsManagedVIP(t *testing.T) {
	srv := &incusfake.Server{
		Clustered: true,
		Members: []api.ClusterMember{
			{ServerName: "node-a", Status: "Online", URL: "https://192.0.2.10:8443"},
		},
	}
	inst := manageInstance("web")
	inst.Location = "node-a"
	srv.Instance = inst
	svc := newTestService(t, map[string]*incusfake.Server{"c1": srv},
		WithProxyListenPolicy([]int{22}, []string{"198.51.100.5"}))

	client, err := svc.client("c1")
	if err != nil {
		t.Fatalf("client() error = %v", err)
	}
	if err := svc.validateProxyListen(client, "c1", inst, "px", "tcp:198.51.100.5:18080"); err != nil {
		t.Fatalf("managed VIP error = %v", err)
	}
	if err := svc.validateProxyListen(client, "c1", inst, "px", "tcp:198.51.100.6:18080"); err == nil {
		t.Fatal("unmanaged VIP expected an error")
	}
}

func TestValidateProxyListenConflicts(t *testing.T) {
	srv := &incusfake.Server{
		Clustered: true,
		Members: []api.ClusterMember{
			{ServerName: "node-a", Status: "Online", URL: "https://192.0.2.10:8443"},
		},
	}
	inst := manageInstance("web")
	inst.Location = "node-a"
	srv.Instance = inst
	srv.Instances = []api.InstanceFull{{
		Instance: api.Instance{
			Name:     "other",
			Location: "node-a",
			ExpandedDevices: api.DevicesMap{
				"px": {"type": "proxy", "listen": "tcp:192.0.2.10:18080", "connect": "tcp:127.0.0.1:80"},
			},
		},
	}}
	svc := newTestService(t, map[string]*incusfake.Server{"c1": srv})

	if _, err := svc.AttachDevice(context.Background(), "c1", "web",
		DeviceRequest{Name: "px", Type: "proxy", Listen: "tcp:192.0.2.10:18080", Connect: "tcp:127.0.0.1:80"}); err == nil ||
		!strings.Contains(err.Error(), "already claimed") {
		t.Fatalf("AttachDevice() conflict error = %v", err)
	}

	// The same device in its own instance is not a conflict.
	srv.Instances[0].Name = "web"
	if _, err := svc.AttachDevice(context.Background(), "c1", "web",
		DeviceRequest{Name: "px", Type: "proxy", Listen: "tcp:192.0.2.10:18080", Connect: "tcp:127.0.0.1:80"}); err != nil {
		t.Fatalf("AttachDevice() own device error = %v", err)
	}
}

func TestProcTableHasListener(t *testing.T) {
	table := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1\n" +
		"   1: 00000000:0016 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1\n" +
		"   2: 0100007F:1F91 00000000:0000 01 00000000:00000000 00:00000000 00000000     0        0 1\n"
	if !procTableHasListener(table, "tcp", net.ParseIP("127.0.0.1"), 8080) {
		t.Fatal("127.0.0.1:8080 should be reported as in use")
	}
	if !procTableHasListener(table, "tcp", net.ParseIP("192.0.2.10"), 22) {
		t.Fatal("wildcard listener should cover every address")
	}
	if procTableHasListener(table, "tcp", net.ParseIP("127.0.0.1"), 8081) {
		t.Fatal("closed socket must not be reported as a listener")
	}
	if procTableHasListener(table, "udp", net.ParseIP("127.0.0.1"), 8080) {
		t.Fatal("tcp table must not answer udp probes")
	}

	v6 := "  sl  local_address                         remote_address                        st\n" +
		"   0: 00000000000000000000000001000000:0050 00000000000000000000000000000000:0000 0A\n"
	if !procTableHasListener(v6, "tcp", net.ParseIP("::1"), 80) {
		t.Fatal("::1:80 should be reported as in use")
	}
}
