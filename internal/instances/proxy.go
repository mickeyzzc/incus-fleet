package instances

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/mickeyzzc/incus-fleet/internal/clusters"
)

// defaultProxyReservedPorts keeps infra services (SSH, DNS, DHCP, HTTP(S),
// fleet itself and the agent gateway) out of reach of a guest proxy device.
var defaultProxyReservedPorts = []int{22, 53, 67, 68, 80, 443, 8080, 8443, 8444}

// proxyEndpoint is a parsed tcp:/udp: proxy endpoint.
type proxyEndpoint struct {
	proto string
	host  string
	port  int
}

// parseProxyEndpoint parses <tcp|udp>:<host>:<port>. IPv6 literals must be
// bracketed, matching the Incus device syntax.
func parseProxyEndpoint(field, value string) (proxyEndpoint, error) {
	proto, rest, ok := strings.Cut(strings.TrimSpace(value), ":")
	if !ok || (proto != "tcp" && proto != "udp") {
		return proxyEndpoint{}, fmt.Errorf("%w: proxy %s must use a tcp or udp scheme", ErrInvalidRequest, field)
	}

	host, portText, err := net.SplitHostPort(rest)
	if err != nil || host == "" || portText == "" {
		return proxyEndpoint{}, fmt.Errorf("%w: proxy %s must be <proto>:<host>:<port>", ErrInvalidRequest, field)
	}

	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return proxyEndpoint{}, fmt.Errorf("%w: proxy %s port must be between 1 and 65535", ErrInvalidRequest, field)
	}

	return proxyEndpoint{proto: proto, host: host, port: port}, nil
}

// validateProxyEndpoint checks a tcp:/udp: proxy endpoint shape.
func validateProxyEndpoint(field, value string) error {
	_, err := parseProxyEndpoint(field, value)

	return err
}

// validateProxyListen applies the host-side policy to a proxy listen value:
// concrete unicast address, no reserved port, owned by the instance's member
// (or an operator-managed VIP), and free on the host when it can be checked.
func (s *Service) validateProxyListen(
	client clusters.InstanceServer,
	clusterName string,
	instance *api.Instance,
	deviceName, listen string,
) error {
	endpoint, err := parseProxyEndpoint("listen", listen)
	if err != nil {
		return err
	}

	ip := net.ParseIP(endpoint.host)
	if ip == nil {
		return fmt.Errorf("%w: proxy listen host %q must be an IP address", ErrInvalidRequest, endpoint.host)
	}
	if ip.IsUnspecified() {
		return fmt.Errorf("%w: proxy listen must name the member address explicitly, not %s", ErrInvalidRequest, endpoint.host)
	}

	if s.proxyPortReserved(endpoint.port) {
		return fmt.Errorf("%w: proxy listen port %d is reserved for host services", ErrInvalidRequest, endpoint.port)
	}

	if err := s.validateProxyListenOwnership(client, clusterName, instance, ip); err != nil {
		return err
	}

	if err := s.checkProxyListenConflicts(client, instance, deviceName, endpoint, ip); err != nil {
		return err
	}

	return nil
}

// validateProxyListenOwnership accepts loopback, an operator-managed VIP, or
// an address the instance's cluster member reports. A standalone (non-cluster)
// server has no member list to compare with, so any concrete unicast address is
// allowed there; the wildcard and reserved-port guards still apply.
func (s *Service) validateProxyListenOwnership(
	client clusters.InstanceServer,
	clusterName string,
	instance *api.Instance,
	ip net.IP,
) error {
	if ip.IsLoopback() {
		return nil
	}
	for _, vip := range s.proxyManagedVIPs {
		if managed := net.ParseIP(vip); managed != nil && managed.Equal(ip) {
			return nil
		}
	}
	if !client.IsClustered() && strings.TrimSpace(instance.Location) == "" {
		return nil
	}

	members, err := client.GetClusterMembers()
	if err != nil {
		return fmt.Errorf("instances: list cluster members for %s: %w", clusterName, err)
	}
	location := strings.TrimSpace(instance.Location)
	var allowed []string
	for _, member := range members {
		if location != "" && member.ServerName != location {
			continue
		}
		addresses := memberAddresses(member)
		allowed = append(allowed, addresses...)
		for _, address := range addresses {
			if parsed := net.ParseIP(address); parsed != nil && parsed.Equal(ip) {
				return nil
			}
		}
	}
	sort.Strings(allowed)
	if len(allowed) == 0 {
		return fmt.Errorf("%w: proxy listen %s cannot be verified: member %q reports no address", ErrInvalidRequest, ip, location)
	}

	return fmt.Errorf("%w: proxy listen %s is not owned by member %q (allowed: %s)",
		ErrInvalidRequest, ip, location, strings.Join(allowed, ", "))
}

// memberAddresses returns the addresses a cluster member's API URL exposes.
func memberAddresses(member api.ClusterMember) []string {
	raw := strings.TrimSpace(member.URL)
	if raw == "" {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	host := parsed.Hostname()
	if net.ParseIP(host) == nil {
		return nil
	}

	return []string{host}
}

// proxyPortReserved reports whether the port belongs to the host services.
func (s *Service) proxyPortReserved(port int) bool {
	for _, reserved := range s.proxyReservedPorts {
		if port == reserved {
			return true
		}
	}

	return false
}

// checkProxyListenConflicts rejects a listen value that another running proxy
// device already claims, and (on the fleet host) one that a host listener
// already owns.
func (s *Service) checkProxyListenConflicts(
	client clusters.InstanceServer,
	instance *api.Instance,
	deviceName string,
	endpoint proxyEndpoint,
	ip net.IP,
) error {
	instances, err := client.GetInstancesFull(api.InstanceTypeAny)
	if err != nil {
		return fmt.Errorf("instances: list instances for proxy conflict check: %w", err)
	}
	location := strings.TrimSpace(instance.Location)
	for _, other := range instances {
		if location != "" && strings.TrimSpace(other.Location) != location {
			continue
		}
		for name, device := range other.ExpandedDevices {
			if device["type"] != "proxy" {
				continue
			}
			if other.Name == instance.Name && name == deviceName {
				continue
			}
			listen, parseErr := parseProxyEndpoint("listen", device["listen"])
			if parseErr != nil || listen.proto != endpoint.proto || listen.port != endpoint.port {
				continue
			}
			otherIP := net.ParseIP(listen.host)
			if otherIP == nil {
				continue
			}
			if otherIP.IsUnspecified() || otherIP.Equal(ip) {
				return fmt.Errorf("%w: proxy listen %s:%d is already claimed by %s/%s",
					ErrInvalidRequest, endpoint.host, endpoint.port, other.Name, name)
			}
		}
	}

	if s.localMember == "" || location != "" && location != s.localMember {
		return nil
	}
	used, err := localListenerConflict(endpoint.proto, ip, endpoint.port)
	if err != nil {
		return nil // conflict probing is best effort; Incus still refuses a busy port
	}
	if used {
		return fmt.Errorf("%w: proxy listen %s:%d is already in use on this host",
			ErrInvalidRequest, endpoint.host, endpoint.port)
	}

	return nil
}

// localListenerConflict reads /proc/net so the check works before Incus tries
// to bind the port. Unsupported platforms report no conflict.
func localListenerConflict(proto string, ip net.IP, port int) (bool, error) {
	if runtime.GOOS != "linux" {
		return false, nil
	}
	files := []string{"/proc/net/tcp", "/proc/net/tcp6"}
	if proto == "udp" {
		files = []string{"/proc/net/udp", "/proc/net/udp6"}
	}
	for _, name := range files {
		data, err := os.ReadFile(name) //nolint:gosec // name is one of the fixed /proc/net tables
		if err != nil {
			return false, err
		}
		if procTableHasListener(string(data), proto, ip, port) {
			return true, nil
		}
	}

	return false, nil
}

// procTableHasListener scans a /proc/net table for a bound local address.
func procTableHasListener(table, proto string, ip net.IP, port int) bool {
	lines := strings.Split(table, "\n")
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		local := fields[1]
		state := fields[3]
		if proto == "tcp" && state != "0A" { // TCP_LISTEN
			continue
		}
		if proto == "udp" && state != "07" { // UDP unconnected (bound)
			continue
		}
		hexIP, hexPort, ok := strings.Cut(local, ":")
		if !ok {
			continue
		}
		value, err := strconv.ParseInt(hexPort, 16, 32)
		if err != nil || int(value) != port {
			continue
		}
		bound := decodeProcIP(hexIP)
		if bound == nil {
			continue
		}
		if bound.IsUnspecified() || bound.Equal(ip) || bound.To4() != nil && ip.To4() != nil && bound.Equal(ip) {
			return true
		}
	}

	return false
}

// decodeProcIP decodes the little-endian hex address used by /proc/net.
func decodeProcIP(value string) net.IP {
	if len(value) != 8 && len(value) != 32 {
		return nil
	}
	raw := make([]byte, len(value)/2)
	for i := 0; i < len(raw); i++ {
		parsed, err := strconv.ParseUint(value[i*2:i*2+2], 16, 8)
		if err != nil {
			return nil
		}
		raw[i] = byte(parsed)
	}
	if len(raw) == 4 {
		reverseBytes(raw)
		return net.IP(raw)
	}
	for offset := 0; offset < len(raw); offset += 4 {
		reverseBytes(raw[offset : offset+4])
	}
	return net.IP(raw)
}

func reverseBytes(value []byte) {
	for left, right := 0, len(value)-1; left < right; left, right = left+1, right-1 {
		value[left], value[right] = value[right], value[left]
	}
}
