package taskrecovery

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hostlink/app/services/taskoutput"
	"hostlink/domain/task"
)

func TestRealSpooledRunIsFoundWithoutPipesAndSpoolsItsExitCode(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads the real /proc")
	}
	spool := taskoutput.New(spoolRoot(t), "tsk_real", "att_real")
	files, err := spool.Create(false)
	require.NoError(t, err)
	goFile := filepath.Join(t.TempDir(), "go")
	script := filepath.Join(t.TempDir(), "4242_script.sh")
	require.NoError(t, os.WriteFile(script, []byte(fmt.Sprintf("echo started\nwhile [ ! -f %q ]; do sleep 0.05; done\necho done\nexit 3\n", goFile)), 0o755))
	cmd := exec.Command("/bin/sh", "-c", taskoutput.ExitRecordingShell, script, spool.ExitPath())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), task.MarkerEnv("tsk_real", "att_real", 4242)...)
	cmd.Stdout, cmd.Stderr = files.Stdout, files.Stderr
	require.NoError(t, cmd.Start())
	files.Close()
	t.Cleanup(func() {
		_ = os.WriteFile(goFile, nil, 0o600)
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	finder := &Finder{ProcRoot: procRootOfGroup(t, cmd.Process.Pid), SelfPID: os.Getpid()}

	leftovers, err := finder.Find()

	require.NoError(t, err)
	require.Len(t, leftovers, 1)
	assert.Equal(t, cmd.Process.Pid, leftovers[0].Leader.PID)
	assert.Equal(t, "tsk_real", leftovers[0].TaskID)
	assert.Empty(t, leftovers[0].Pipes)
	live := newRunLiveness(finder, leftovers[0], time.Minute)
	assert.True(t, live.alive())

	require.NoError(t, os.WriteFile(goFile, nil, 0o600))
	_ = cmd.Wait()

	code, ok := spool.ExitCode()
	require.True(t, ok)
	assert.Equal(t, 3, code)
	result, ok := spool.Result()
	require.True(t, ok)
	assert.Equal(t, "started\ndone\n", result.Stdout)
	assert.False(t, live.alive())
}
