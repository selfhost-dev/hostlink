package containermetrics

import (
	"testing"
	"time"
)

func TestWorkingSetLeavesOutReclaimablePageCache(t *testing.T) {
	cases := []struct {
		name  string
		usage uint64
		stats map[string]uint64
		want  uint64
	}{
		// The local repro: 1.73 GB usage on cgroup v2, 1.57 GB of it inactive_file; docker stats said 148 MiB.
		{"cgroup v2", 1_730_519_040, map[string]uint64{"inactive_file": 1_574_043_648, "anon": 108_650_496}, 156_475_392},
		{"cgroup v1 counts child cgroups too", 900, map[string]uint64{"total_inactive_file": 300, "inactive_file": 100, "cache": 500}, 600},
		{"old v1 without total_inactive_file", 900, map[string]uint64{"cache": 500}, 400},
		{"nothing to subtract", 900, map[string]uint64{}, 900},
		{"a stat larger than usage never wraps", 100, map[string]uint64{"inactive_file": 500}, 100},
	}
	for _, c := range cases {
		if got := workingSetBytes(c.usage, c.stats); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

func TestACounterThatWentDownReadsZeroNotAWrappedRate(t *testing.T) {
	if got := perSecond(18_000, 2_000, 20); got != 800 {
		t.Fatalf("a normal delta: got %v", got)
	}
	// docker restart keeps the id but restarts the counters: hostlink sent 7.7e17 B/s.
	if got := perSecond(1_024, 9_000_000, 20); got != 0 {
		t.Fatalf("a counter that went down must read 0, got %v", got)
	}
	if got := perSecond(10, 5, 0); got != 0 {
		t.Fatalf("no elapsed time: got %v", got)
	}
}

func TestStatsOfContainersThatAreGoneAreForgotten(t *testing.T) {
	cc := &containerCollector{lastStats: map[string]lastStats{
		"kept": {collectedAt: time.Now()},
		"gone": {collectedAt: time.Now()},
	}}
	cc.forgetExcept(map[string]bool{"kept": true})

	if _, ok := cc.lastStats["gone"]; ok {
		t.Fatal("a container that is gone must be forgotten")
	}
	if _, ok := cc.lastStats["kept"]; !ok {
		t.Fatal("a container still running must be kept")
	}
}
