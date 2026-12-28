package networkmetrics

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"hostlink/domain/metrics"

	"github.com/shirou/gopsutil/v4/net"
)

type NetworkStats struct {
	RecvBytes uint64
	SentBytes uint64
}

// NetworkCollector returns the cumulative counters of the interfaces that carry the
// host's own traffic, keyed by interface name.
type NetworkCollector interface {
	NetworkIO(ctx context.Context) (map[string]NetworkStats, error)
}

type Collector interface {
	Collect(ctx context.Context) (metrics.NetworkMetrics, error)
}

type Config struct {
	Collector NetworkCollector
	Now       func() time.Time
}

type collector struct {
	sys      NetworkCollector
	now      func() time.Time
	last     map[string]NetworkStats
	lastTime time.Time
}

func New() Collector {
	return NewWithConfig(nil)
}

func NewWithConfig(cfg *Config) Collector {
	c := &collector{sys: &gopsutilCollector{}, now: time.Now}
	if cfg != nil && cfg.Collector != nil {
		c.sys = cfg.Collector
	}
	if cfg != nil && cfg.Now != nil {
		c.now = cfg.Now
	}
	return c
}

// Collect is the host's receive and send rate since the previous collection, summed
// over interfaces with a baseline per interface: one whose counter went down (reset)
// or that just appeared adds nothing for that sample, where a single summed baseline
// wrapped to about 1e18 bytes a second or hid the drop inside another interface's rise.
func (c *collector) Collect(ctx context.Context) (metrics.NetworkMetrics, error) {
	var m metrics.NetworkMetrics

	current, err := c.sys.NetworkIO(ctx)
	if err != nil {
		return m, nil
	}
	now := c.now()
	previous, previousTime := c.last, c.lastTime
	c.last, c.lastTime = current, now
	if previous == nil {
		return m, nil
	}

	elapsed := now.Sub(previousTime).Seconds()
	if elapsed <= 0 {
		return m, nil
	}
	var recv, sent uint64
	for name, cur := range current {
		prev, ok := previous[name]
		if !ok {
			continue
		}
		if cur.RecvBytes >= prev.RecvBytes {
			recv += cur.RecvBytes - prev.RecvBytes
		}
		if cur.SentBytes >= prev.SentBytes {
			sent += cur.SentBytes - prev.SentBytes
		}
	}
	m.RecvBytesPerSec = float64(recv) / elapsed
	m.SentBytesPerSec = float64(sent) / elapsed
	return m, nil
}

type gopsutilCollector struct{}

func (g *gopsutilCollector) NetworkIO(ctx context.Context) (map[string]NetworkStats, error) {
	counters, err := net.IOCountersWithContext(ctx, true)
	if err != nil {
		return nil, err
	}
	if len(counters) == 0 {
		return nil, fmt.Errorf("no network counters returned")
	}
	ipv4, _ := os.ReadFile("/proc/net/route")
	ipv6, _ := os.ReadFile("/proc/net/ipv6_route")
	return countedInterfaces(counters, defaultRouteInterfaces(string(ipv4), string(ipv6))), nil
}

// countedInterfaces keeps the interfaces that carry a default route: the host's way
// out, whose counters are what it really receives and sends. Summing every interface
// counted a container's traffic two or three times (in on the NIC, out of the Docker
// bridge, into the container's veth) plus loopback, bonds with their members, VLANs
// with their parent, and private-network NICs. With no default route readable it
// falls back to leaving out interfaces known to be virtual.
func countedInterfaces(counters []net.IOCountersStat, defaults map[string]bool) map[string]NetworkStats {
	out := make(map[string]NetworkStats)
	for _, c := range counters {
		if !countedInterface(c.Name) || (len(defaults) > 0 && !defaults[c.Name]) {
			continue
		}
		out[c.Name] = NetworkStats{RecvBytes: c.BytesRecv, SentBytes: c.BytesSent}
	}
	return out
}

// rtfReject is the kernel's RTF_REJECT route flag: an unreachable route, not a way out.
const rtfReject = 0x0200

// defaultRouteInterfaces reads /proc/net/route and /proc/net/ipv6_route and returns
// the interfaces with a usable default route (destination 0.0.0.0/0 or ::/0):
// reject routes and loopback are left out (the kernel's unreachable IPv6 default
// sits on lo). ipv6_route lists every routing table, so a VPN's default in its own
// table (wg-quick, a Tailscale exit node) appears too; countedInterfaces drops
// those tunnels by name, since their traffic is already counted on the NIC.
func defaultRouteInterfaces(ipv4, ipv6 string) map[string]bool {
	out := make(map[string]bool)
	for i, line := range strings.Split(ipv4, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 8 {
			continue
		}
		if f[1] == "00000000" && f[7] == "00000000" && f[0] != "lo" && !rejected(f[3]) {
			out[f[0]] = true
		}
	}
	for _, line := range strings.Split(ipv6, "\n") {
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		if f[0] == strings.Repeat("0", 32) && f[1] == "00" && f[9] != "lo" && !rejected(f[8]) {
			out[f[9]] = true
		}
	}
	return out
}

func rejected(hexFlags string) bool {
	flags, err := strconv.ParseUint(hexFlags, 16, 32)
	return err == nil && flags&rtfReject != 0
}

// virtualInterfacePrefixes are the fallback's interfaces whose traffic is already
// counted on a physical one: loopback, Docker's bridges and each container's veth
// end, and overlay or VPN tunnels.
var virtualInterfacePrefixes = []string{
	"lo", "docker", "br-", "veth", "virbr", "cni", "flannel", "cali", "vxlan", "tun", "tap", "wg", "tailscale",
}

func countedInterface(name string) bool {
	for _, prefix := range virtualInterfacePrefixes {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}
