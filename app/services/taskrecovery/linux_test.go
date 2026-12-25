package taskrecovery

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hostlink/domain/task"
)

// startRealRun starts a task-shaped run as the task runner does (own process group, markers in
// its environment, a *_script.sh script) and returns it with a proc root that shows only it, so
// the test reads real /proc files but can never touch another process.
func startRealRun(t *testing.T, taskID, attemptID string) (*exec.Cmd, *Finder) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("reads the real /proc")
	}
	script := filepath.Join(t.TempDir(), "4242_script.sh")
	require.NoError(t, os.WriteFile(script, []byte("sleep 30 & wait\n"), 0o755))
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), task.MarkerEnv(taskID, attemptID, 4242)...)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})

	root := t.TempDir()
	require.Eventually(t, func() bool {
		// The shell and its sleep: link every process of the run's group.
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return false
		}
		linked := 0
		for _, entry := range entries {
			pid, err := strconv.Atoi(entry.Name())
			if err != nil {
				continue
			}
			if pgid, err := syscall.Getpgid(pid); err == nil && pgid == cmd.Process.Pid {
				_ = os.Symlink(filepath.Join("/proc", entry.Name()), filepath.Join(root, entry.Name()))
				linked++
			}
		}
		return linked >= 2
	}, 5*time.Second, 10*time.Millisecond)
	return cmd, &Finder{ProcRoot: root, SelfPID: os.Getpid()}
}

func TestRealRunIsFoundAsAMarkedTaskScriptGroup(t *testing.T) {
	cmd, finder := startRealRun(t, "tsk_real", "att_real")

	leftovers, err := finder.Find()

	require.NoError(t, err)
	require.Len(t, leftovers, 1)
	assert.Equal(t, cmd.Process.Pid, leftovers[0].Leader.PID)
	assert.True(t, leftovers[0].Leader.Script)
	assert.Equal(t, "att_real", leftovers[0].AttemptID)
	assert.GreaterOrEqual(t, len(leftovers[0].Members), 2)
}

// TestRealRunWithoutARecordIsAdoptedAndNeverKilled: a wiped store or local delivery off; the
// run keeps running and the hello claims no complete snapshot until it exits.
func TestRealRunWithoutARecordIsAdoptedAndNeverKilled(t *testing.T) {
	cmd, finder := startRealRun(t, "tsk_real", "att_real")

	result, err := Recover(newStore(t), finder, fastOptions)

	require.NoError(t, err)
	require.Len(t, result.Adopted, 1)
	assert.Nil(t, syscall.Kill(cmd.Process.Pid, 0), "the run is alive")
	assert.Equal(t, "leftover_task_alive", result.SnapshotGate()())

	require.NoError(t, syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL))
	require.Eventually(t, func() bool { return result.SnapshotGate()() == "" }, 5*time.Second, 10*time.Millisecond)
}

func TestRealRunWithARunningRecordIsAdoptedAndWaitedFor(t *testing.T) {
	cmd, finder := startRealRun(t, "tsk_real", "att_real")
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_real", "att_real"))

	result, err := Recover(store, finder, fastOptions)

	require.NoError(t, err)
	require.Len(t, result.Adopted, 1)
	runs := result.AdoptedRuns()
	waited := make(chan error, 1)
	go func() { waited <- runs[0].Wait(context.Background()) }()
	select {
	case err := <-waited:
		t.Fatalf("Wait returned %v while the run lives", err)
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL))
	select {
	case err := <-waited:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after the run ended")
	}
}
