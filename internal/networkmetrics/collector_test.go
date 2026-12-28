package networkmetrics

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/net"
	"github.com/stretchr/testify/assert"
)

type mockNetworkCollector struct {
	stats NetworkStats
	err   error
}

func (m *mockNetworkCollector) NetworkIO(ctx context.Context) (NetworkStats, error) {
	return m.stats, m.err
}

// TestCollect_FirstCollection_ReturnsZero - first collection stores baseline, returns 0
func TestCollect_FirstCollection_ReturnsZero(t *testing.T) {
	mock := &mockNetworkCollector{
		stats: NetworkStats{RecvBytes: 1000, SentBytes: 500},
	}

	c := NewWithConfig(&Config{Collector: mock})
	metrics, err := c.Collect(context.Background())

	assert.NoError(t, err)
	assert.Equal(t, 0.0, metrics.RecvBytesPerSec)
	assert.Equal(t, 0.0, metrics.SentBytesPerSec)
}

// TestCollect_SecondCollection_ReturnsDelta - second collection calculates bytes per second
func TestCollect_SecondCollection_ReturnsDelta(t *testing.T) {
	mock := &mockNetworkCollector{}

	c := NewWithConfig(&Config{Collector: mock})

	// First collection - baseline
	mock.stats = NetworkStats{RecvBytes: 1000, SentBytes: 500}
	c.Collect(context.Background())

	time.Sleep(time.Millisecond) // ensure clock advances so elapsed > 0

	// Second collection - delta
	mock.stats = NetworkStats{RecvBytes: 2000, SentBytes: 1500}

	metrics, err := c.Collect(context.Background())

	assert.NoError(t, err)
	assert.Greater(t, metrics.RecvBytesPerSec, 0.0)
	assert.Greater(t, metrics.SentBytesPerSec, 0.0)
}

// TestCollect_Failure_ReturnsZero - failure returns zero metrics with nil error
func TestCollect_Failure_ReturnsZero(t *testing.T) {
	mock := &mockNetworkCollector{
		err: errors.New("network error"),
	}

	c := NewWithConfig(&Config{Collector: mock})
	metrics, err := c.Collect(context.Background())

	assert.NoError(t, err)
	assert.Equal(t, 0.0, metrics.RecvBytesPerSec)
	assert.Equal(t, 0.0, metrics.SentBytesPerSec)
}

func TestCollect_ACounterThatWentDownReadsZero(t *testing.T) {
	mock := &mockNetworkCollector{stats: NetworkStats{RecvBytes: 9_000_000, SentBytes: 9_000_000}}
	c := NewWithConfig(&Config{Collector: mock})
	c.Collect(context.Background())
	time.Sleep(time.Millisecond)

	mock.stats = NetworkStats{RecvBytes: 1_000, SentBytes: 9_500_000}
	m, err := c.Collect(context.Background())

	assert.NoError(t, err)
	assert.Equal(t, 0.0, m.RecvBytesPerSec, "a sum that went down (an interface went away) must not wrap to ~1e18")
	assert.Greater(t, m.SentBytesPerSec, 0.0)
	assert.Less(t, m.SentBytesPerSec, 1e12)
}

func TestCountedInterfacesAreThePhysicalOnes(t *testing.T) {
	for _, name := range []string{"eth0", "ens5", "enp1s0", "eno1", "wlan0", "bond0"} {
		assert.True(t, countedInterface(name), name)
	}
	for _, name := range []string{"lo", "docker0", "br-3f2a1b", "veth9a1c2d3", "virbr0", "cni0", "flannel.1",
		"cali1234", "vxlan.calico", "tun0", "tap0", "wg0", "tailscale0", "docker_gwbridge"} {
		assert.False(t, countedInterface(name), name)
	}
}

func TestPhysicalSumAddsOnlyCountedInterfaces(t *testing.T) {
	got := physicalSum([]net.IOCountersStat{
		{Name: "eth0", BytesRecv: 100, BytesSent: 10},
		{Name: "ens6", BytesRecv: 50, BytesSent: 5},
		{Name: "lo", BytesRecv: 1_000, BytesSent: 1_000},
		{Name: "docker0", BytesRecv: 700, BytesSent: 700},
		{Name: "veth1", BytesRecv: 300, BytesSent: 300},
	})
	assert.Equal(t, NetworkStats{RecvBytes: 150, SentBytes: 15}, got)
}
