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
	byIf  map[string]NetworkStats
	err   error
}

func (m *mockNetworkCollector) NetworkIO(ctx context.Context) (map[string]NetworkStats, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.byIf != nil {
		return m.byIf, nil
	}
	return map[string]NetworkStats{"eth0": m.stats}, nil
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

type fakeClock struct{ t time.Time }

func (f *fakeClock) now() time.Time { return f.t }

func clockedNetwork(mock *mockNetworkCollector) (Collector, *fakeClock) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	return NewWithConfig(&Config{Collector: mock, Now: clk.now}), clk
}

func TestCollect_ACounterThatWentDownReadsZero(t *testing.T) {
	mock := &mockNetworkCollector{stats: NetworkStats{RecvBytes: 9_000_000, SentBytes: 9_000_000}}
	c, clk := clockedNetwork(mock)
	c.Collect(context.Background())
	clk.t = clk.t.Add(20 * time.Second)

	mock.stats = NetworkStats{RecvBytes: 1_000, SentBytes: 9_500_000}
	m, err := c.Collect(context.Background())

	assert.NoError(t, err)
	assert.Equal(t, 0.0, m.RecvBytesPerSec, "a counter that went down must not wrap to ~1e18")
	assert.Equal(t, 25_000.0, m.SentBytesPerSec)
}

func TestCollect_EachInterfaceHasItsOwnBaseline(t *testing.T) {
	mock := &mockNetworkCollector{byIf: map[string]NetworkStats{
		"eth0": {RecvBytes: 1_000, SentBytes: 1_000},
		"eth1": {RecvBytes: 5_000_000, SentBytes: 5_000_000},
	}}
	c, clk := clockedNetwork(mock)
	c.Collect(context.Background())
	clk.t = clk.t.Add(10 * time.Second)

	mock.byIf = map[string]NetworkStats{
		"eth0": {RecvBytes: 6_000_001, SentBytes: 21_000},
		"eth1": {RecvBytes: 10, SentBytes: 10},
		"eth2": {RecvBytes: 9_000_000, SentBytes: 9_000_000},
	}
	m, _ := c.Collect(context.Background())

	assert.Equal(t, 599_900.1, m.RecvBytesPerSec, "eth1's reset and eth2's arrival add nothing; eth0's rise is not hidden")
	assert.Equal(t, 2_000.0, m.SentBytesPerSec)
}

func TestDefaultRouteInterfacesAreTheOnesCounted(t *testing.T) {
	ipv4 := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"eth0\t00000000\t0101A8C0\t0003\t0\t0\t0\t00000000\t0\t0\t0\n" +
		"eth0\t0001A8C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n" +
		"enp7s0\t0000000A\t00000000\t0001\t0\t0\t0\t000000FF\t0\t0\t0\n" +
		"docker0\t000011AC\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0\n"
	ipv6 := "00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000400 00000001 00000000 00000003 eth0\n" +
		"00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 ffffffff 00000001 00000000 00200200 lo\n"
	assert.Equal(t, map[string]bool{"eth0": true}, defaultRouteInterfaces(ipv4, ipv6))

	counters := []net.IOCountersStat{
		{Name: "eth0", BytesRecv: 100, BytesSent: 10},
		{Name: "enp7s0", BytesRecv: 50, BytesSent: 5},
		{Name: "lo", BytesRecv: 1_000, BytesSent: 1_000},
		{Name: "docker0", BytesRecv: 700, BytesSent: 700},
		{Name: "veth1", BytesRecv: 300, BytesSent: 300},
	}
	assert.Equal(t, map[string]NetworkStats{"eth0": {RecvBytes: 100, SentBytes: 10}},
		countedInterfaces(counters, defaultRouteInterfaces(ipv4, ipv6)), "the private network NIC and Docker's interfaces are left out")
	assert.Equal(t, map[string]NetworkStats{"eth0": {RecvBytes: 100, SentBytes: 10}, "enp7s0": {RecvBytes: 50, SentBytes: 5}},
		countedInterfaces(counters, nil), "with no routes readable, only known virtual interfaces are left out")
}

func TestCountedInterfacesInTheFallbackAreThePhysicalOnes(t *testing.T) {
	for _, name := range []string{"eth0", "ens5", "enp1s0", "eno1", "wlan0", "bond0"} {
		assert.True(t, countedInterface(name), name)
	}
	for _, name := range []string{"lo", "docker0", "br-3f2a1b", "veth9a1c2d3", "virbr0", "cni0", "flannel.1",
		"cali1234", "vxlan.calico", "tun0", "tap0", "wg0", "tailscale0", "docker_gwbridge"} {
		assert.False(t, countedInterface(name), name)
	}
}

const ipv4Header = "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n"

func ipv6Default(iface, flags string) string {
	return "00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000400 00000001 00000000 " + flags + " " + iface + "\n"
}

func TestAnIPv6OnlyHostCountsItsIPv6DefaultRoute(t *testing.T) {
	assert.Equal(t, map[string]bool{"enp1s0": true}, defaultRouteInterfaces(ipv4Header, ipv6Default("enp1s0", "00000003")))
}

func TestTwoDefaultRoutesAreBothCounted(t *testing.T) {
	ipv4 := ipv4Header +
		"eth0\t00000000\t0101A8C0\t0003\t0\t0\t100\t00000000\t0\t0\t0\n" +
		"eth1\t00000000\t0102A8C0\t0003\t0\t0\t200\t00000000\t0\t0\t0\n"
	assert.Equal(t, map[string]bool{"eth0": true, "eth1": true}, defaultRouteInterfaces(ipv4, ""))
}

func TestRejectRoutesAndVPNTunnelsAreNotCounted(t *testing.T) {
	ipv6 := ipv6Default("eth0", "00000003") + ipv6Default("wg0", "00000001") + ipv6Default("eth1", "00200200")
	defaults := defaultRouteInterfaces(ipv4Header, ipv6)
	assert.Equal(t, map[string]bool{"eth0": true, "wg0": true}, defaults, "a reject route is no way out")

	counted := countedInterfaces([]net.IOCountersStat{
		{Name: "eth0", BytesRecv: 100, BytesSent: 10},
		{Name: "wg0", BytesRecv: 90, BytesSent: 9},
	}, defaults)
	assert.Equal(t, map[string]NetworkStats{"eth0": {RecvBytes: 100, SentBytes: 10}}, counted,
		"a VPN's default in its own table is carried by eth0 already")
}
