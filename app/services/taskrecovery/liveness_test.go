package taskrecovery

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hostlink/domain/task"
)

func findOne(t *testing.T, fs *fakeProcFS) Leftover {
	t.Helper()
	leftovers, err := fs.finder().Find()
	require.NoError(t, err)
	require.Len(t, leftovers, 1)
	return leftovers[0]
}

// TestRunEndsWhenNoProcessHoldsItsOutputPipes: a background child whose output is redirected
// does not keep the run alive, as it would not keep a normal run alive (R4-2).
func TestRunEndsWhenNoProcessHoldsItsOutputPipes(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(pipedShell(100, "tsk_a", "att_a"))
	run := findOne(t, fs)
	fs.add(fakeProc{pid: 101, ppid: 100, pgid: 100, env: task.MarkerEnv("tsk_a", "att_a", 4242), cmdline: []string{"daemon"},
		fds: map[string]string{"1": "/var/log/daemon.log", "2": "/var/log/daemon.log"}})
	live := newRunLiveness(fs.finder(), run, time.Hour)
	require.True(t, live.alive())

	fs.remove(100)

	assert.False(t, live.alive())
}

// TestRunLastsWhileAChildHoldsItsOutputPipe: as a normal run lasts until its output reaches
// EOF.
func TestRunLastsWhileAChildHoldsItsOutputPipe(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(pipedShell(100, "tsk_a", "att_a"))
	run := findOne(t, fs)
	fs.add(fakeProc{pid: 101, ppid: 100, pgid: 100, env: task.MarkerEnv("tsk_a", "att_a", 4242), cmdline: []string{"sleep", "240"},
		fds: map[string]string{"1": "pipe:[11]"}})
	live := newRunLiveness(fs.finder(), run, 0)

	fs.remove(100)
	assert.True(t, live.alive())

	fs.remove(101)
	assert.False(t, live.alive())
}

// TestRunWithoutPipesLastsAGraceAfterItsLeader: the fallback when the leader's output was not a
// pipe: its other processes keep it alive for at most the grace.
func TestRunWithoutPipesLastsAGraceAfterItsLeader(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_a", "att_a"))
	run := findOne(t, fs)
	fs.add(fakeProc{pid: 101, ppid: 100, pgid: 100, env: task.MarkerEnv("tsk_a", "att_a", 4242), cmdline: []string{"daemon"}})
	live := newRunLiveness(fs.finder(), run, 50*time.Millisecond)

	fs.remove(100)
	assert.True(t, live.alive(), "inside the grace")

	time.Sleep(60 * time.Millisecond)
	assert.False(t, live.alive(), "after the grace, a leftover background process does not keep the run")
}

// TestRunLivenessIgnoresAnotherRunsProcesses: a process with other markers holding a pipe of the
// same inode is not this run.
func TestRunLivenessIgnoresAnotherRunsProcesses(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(pipedShell(100, "tsk_a", "att_a"))
	run := findOne(t, fs)
	fs.add(fakeProc{pid: 300, ppid: 1, pgid: 300, env: task.MarkerEnv("tsk_b", "att_b", 4242), cmdline: []string{"x"}, fds: map[string]string{"1": "pipe:[11]"}})
	live := newRunLiveness(fs.finder(), run, 0)

	fs.remove(100)

	assert.False(t, live.alive())
}

// TestOldRunGateOpensWhenNoProcessHoldsItsOutputPipes: the same rule for an older agent's
// unmarked run (R4-2).
func TestOldRunGateOpensWhenNoProcessHoldsItsOutputPipes(t *testing.T) {
	fs := newFakeProcFS(t)
	scope := "0::/system.slice/hostlink-task-1223-5.scope\n"
	fs.add(fakeProc{pid: 200, ppid: 1, pgid: 1223, cmdline: []string{"/bin/sh", "-c", "/tmp/9_script.sh"}, cgroup: scope,
		fds: map[string]string{"1": "pipe:[21]", "2": "pipe:[22]"}})
	fs.add(fakeProc{pid: 202, ppid: 200, pgid: 1223, cmdline: []string{"daemon"}, cgroup: scope,
		fds: map[string]string{"1": "/var/log/d.log"}})

	result, err := Recover(nil, fs.finder(), fastOptions)
	require.NoError(t, err)
	require.Len(t, result.Unmatched, 1)
	gate := result.ReportGate()
	assert.Equal(t, "leftover_task_alive", gate())

	fs.remove(200)

	assert.Equal(t, "", gate(), "the daemon with redirected output does not hold the gate")
	assert.True(t, fs.exists(202), "and it is left running")
}

// TestRunLivenessLatchesOnceTheRunEnded: a run never comes back, so /proc is not consulted for
// it again (R5-3).
func TestRunLivenessLatchesOnceTheRunEnded(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(pipedShell(100, "tsk_a", "att_a"))
	run := findOne(t, fs)
	finder := fs.finder()
	live := newRunLiveness(finder, run, 0)

	fs.remove(100)
	require.False(t, live.alive())
	fs.add(pipedShell(100, "tsk_a", "att_a"))

	assert.False(t, live.alive())
}

// TestRunLivenessKeepsTheLastAnswerWhenProcCannotBeListed: a transient listing error must not
// end a run whose leader exited while a child holds its pipe (R5-5).
func TestRunLivenessKeepsTheLastAnswerWhenProcCannotBeListed(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(pipedShell(100, "tsk_a", "att_a"))
	run := findOne(t, fs)
	fs.add(fakeProc{pid: 101, ppid: 100, pgid: 100, env: task.MarkerEnv("tsk_a", "att_a", 4242), cmdline: []string{"sleep", "240"},
		fds: map[string]string{"1": "pipe:[11]"}})
	finder := fs.finder()
	live := newRunLiveness(finder, run, 0)
	fs.remove(100)
	require.True(t, live.alive())

	finder.ProcRoot = fs.root + "-gone"

	assert.True(t, live.alive())
}

// TestRunLivenessReadsOnlyTheStandardFds: a pipe held on another fd is not inherited output
// (R5-4).
func TestRunLivenessReadsOnlyTheStandardFds(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(pipedShell(100, "tsk_a", "att_a"))
	run := findOne(t, fs)
	fs.add(fakeProc{pid: 101, ppid: 100, pgid: 100, env: task.MarkerEnv("tsk_a", "att_a", 4242), cmdline: []string{"server"},
		fds: map[string]string{"1": "/var/log/s.log", "7": "pipe:[11]"}})
	live := newRunLiveness(fs.finder(), run, 0)

	fs.remove(100)

	assert.False(t, live.alive())
}
