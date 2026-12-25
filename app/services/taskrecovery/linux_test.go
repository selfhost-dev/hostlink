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
	return startRealScript(t, taskID, attemptID, "sleep 30 & wait\n")
}

// startRealScript runs body as the task script with its stdout and stderr on a pipe, as the
// runner does; the test keeps only the read end, so the run's processes hold the write ends.
func startRealScript(t *testing.T, taskID, attemptID, body string) (*exec.Cmd, *Finder) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("reads the real /proc")
	}
	script := filepath.Join(t.TempDir(), "4242_script.sh")
	require.NoError(t, os.WriteFile(script, []byte(body), 0o755))
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), task.MarkerEnv(taskID, attemptID, 4242)...)
	read, write, err := os.Pipe()
	require.NoError(t, err)
	cmd.Stdout, cmd.Stderr = write, write
	require.NoError(t, cmd.Start())
	_ = write.Close()
	t.Cleanup(func() { _ = read.Close() })
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})

	return cmd, &Finder{ProcRoot: procRootOfGroup(t, cmd.Process.Pid), SelfPID: os.Getpid()}
}

func procRootOfGroup(t *testing.T, pgid int) string {
	t.Helper()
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
			if group, err := syscall.Getpgid(pid); err == nil && group == pgid {
				_ = os.Symlink(filepath.Join("/proc", entry.Name()), filepath.Join(root, entry.Name()))
				linked++
			}
		}
		return linked >= 2
	}, 5*time.Second, 10*time.Millisecond)
	return root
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

// TestRealRunEndsWhenItsScriptExitsLeavingARedirectedBackgroundChild: the faithful equivalent of
// a normal run (R4-2): the background child keeps running, unkilled, but no longer holds the
// output pipe, so the adopted run ends.
func TestRealRunEndsWhenItsScriptExitsLeavingARedirectedBackgroundChild(t *testing.T) {
	cmd, finder := startRealScript(t, "tsk_real", "att_real", "sleep 30 >/dev/null 2>&1 &\nsleep 0.5\n")
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_real", "att_real"))
	result, err := Recover(store, finder, fastOptions)
	require.NoError(t, err)
	require.Len(t, result.Adopted, 1)
	require.NotEmpty(t, result.Adopted[0].Pipes, "the leader's output is a pipe")

	runs := result.AdoptedRuns()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, runs[0].Wait(ctx), "the run ends when its script exits")
	_ = cmd.Wait()
}
