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
}

func TestDockerDropIn_RequiresTheUnlock(t *testing.T) {
	kv := readUnitFile(t, "docker-after-unlock.conf")

	assert.Equal(t, "selfhost-unlock.service", kv["Requires"], "Docker must not start on an empty, unmounted data directory")
	assert.Equal(t, "selfhost-unlock.service", kv["After"])
}
