package networkmetrics

import (
	"context"
	"fmt"
	"strings"
	"time"

	"hostlink/domain/metrics"

	"github.com/shirou/gopsutil/v4/net"
)

type NetworkStats struct {
	RecvBytes uint64
	SentBytes uint64
}

type NetworkCollector interface {
	NetworkIO(ctx context.Context) (NetworkStats, error)
}

type Collector interface {
	Collect(ctx context.Context) (metrics.NetworkMetrics, error)
}

type Config struct {
	Collector NetworkCollector
}

type collector struct {
	sys         NetworkCollector
	lastNetwork *NetworkStats
	lastTime    time.Time
}

func New() Collector {
	return NewWithConfig(nil)
}

func NewWithConfig(cfg *Config) Collector {
	var sys NetworkCollector
	if cfg != nil && cfg.Collector != nil {
		sys = cfg.Collector
	} else {
		sys = &gopsutilCollector{}
	}
	return &collector{
		sys: sys,
	}
}

func (c *collector) Collect(ctx context.Context) (metrics.NetworkMetrics, error) {
	var m metrics.NetworkMetrics

	current, err := c.sys.NetworkIO(ctx)
	if err != nil {
		return m, nil
	}

	if c.lastNetwork == nil {
		c.lastNetwork = &current
		c.lastTime = time.Now()
		return m, nil
	}

	elapsed := time.Since(c.lastTime).Seconds()
	if elapsed == 0 {
		return m, nil
	}

	m.RecvBytesPerSec = perSecond(current.RecvBytes, c.lastNetwork.RecvBytes, elapsed)
	m.SentBytesPerSec = perSecond(current.SentBytes, c.lastNetwork.SentBytes, elapsed)

	c.lastNetwork = &current
	c.lastTime = time.Now()

	return m, nil
}

// perSecond is a cumulative counter's rate between two samples. A sum lower than
// before (an interface went away, its counts with it) reads 0 for that sample,
// where the unsigned subtraction used to wrap to about 1e18 bytes a second.
func perSecond(current, previous uint64, elapsedSeconds float64) float64 {
	if elapsedSeconds <= 0 || current < previous {
		return 0
	}
	return float64(current-previous) / elapsedSeconds
}

type gopsutilCollector struct{}

func (g *gopsutilCollector) NetworkIO(ctx context.Context) (NetworkStats, error) {
	counters, err := net.IOCountersWithContext(ctx, true)
	if err != nil {
		return NetworkStats{}, err
	}
	if len(counters) == 0 {
		return NetworkStats{}, fmt.Errorf("no network counters returned")
	}
	return physicalSum(counters), nil
}

// virtualInterfacePrefixes are interfaces whose traffic is already counted on a
// physical one: loopback, Docker's bridges and each container's veth end, and
// overlay or VPN tunnels. Summing them counted a container's traffic two or three
// times (in on the NIC, out of the bridge, into the veth).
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

// physicalSum adds up the host's own interfaces only.
func physicalSum(counters []net.IOCountersStat) NetworkStats {
	var sum NetworkStats
	for _, c := range counters {
		if countedInterface(c.Name) {
			sum.RecvBytes += c.BytesRecv
			sum.SentBytes += c.BytesSent
		}
	}
	return sum
}
