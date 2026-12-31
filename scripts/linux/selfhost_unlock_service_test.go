package linux_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readUnitFile(t *testing.T, name string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)

	kv := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		if key, value, ok := strings.Cut(line, "="); ok {
			kv[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return kv
}

func TestUnlockUnit_RunsOnceBeforeDockerWithTheAgentsSettings(t *testing.T) {
	kv := readUnitFile(t, "selfhost-unlock.service")

	assert.Equal(t, "oneshot", kv["Type"])
	assert.Equal(t, "yes", kv["RemainAfterExit"])
	assert.Equal(t, "/usr/bin/hostlink disk-unlock", kv["ExecStart"])
	assert.Equal(t, "/etc/hostlink/hostlink.env", kv["EnvironmentFile"], "the control-plane URL and the agent key path come from the agent's env file")
	assert.Equal(t, "infinity", kv["TimeoutStartSec"], "a control plane that is down must not fail the unlock for good")
	assert.Contains(t, kv["Before"], "docker.service")
	assert.Contains(t, kv["Before"], "containerd.service")
	assert.Contains(t, kv["After"], "network-online.target")
	assert.Contains(t, kv["Wants"], "network-online.target")
	assert.Equal(t, "multi-user.target", kv["WantedBy"])
	assert.Equal(t, "/usr/bin/hostlink disk-lock", kv["ExecStop"], "at shutdown the filesystem is unmounted and the container closed")
	assert.Equal(t, "on-failure", kv["Restart"], "a step that fails must not leave Docker down until someone steps in")
	assert.Equal(t, "30", kv["RestartSec"])
	assert.Equal(t, "0", kv["LimitCORE"], "no core dump may hold the key")
	assert.Contains(t, kv["After"], "time-sync.target", "signed requests need a correct clock")
}

func TestDockerAndContainerdDropIns_RequireTheUnlock(t *testing.T) {
	for _, name := range []string{"docker-after-unlock.conf", "containerd-after-unlock.conf"} {
		kv := readUnitFile(t, name)

		assert.Equal(t, "selfhost-unlock.service", kv["Requires"], "%s: must not start on an empty, unmounted data directory", name)
		assert.Equal(t, "selfhost-unlock.service", kv["After"], name)
		assert.Equal(t, "/srv/selfhost-data", kv["RequiresMountsFor"], "%s: stops before the data filesystem is unmounted", name)
	}
}
