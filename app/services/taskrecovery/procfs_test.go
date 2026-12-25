package taskrecovery

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hostlink/domain/task"
)

func TestFindListsAMarkedRunWithItsProcessGroup(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_a", "att_a"))
	child := fakeProc{pid: 101, ppid: 100, pgid: 100, env: task.MarkerEnv("tsk_a", "att_a", 4242), cmdline: []string{"sleep", "240"}}
	fs.add(child)

	leftovers, err := fs.finder().Find()

	require.NoError(t, err)
	require.Len(t, leftovers, 1)
	l := leftovers[0]
	assert.True(t, l.Marked)
	assert.Equal(t, "tsk_a", l.TaskID)
	assert.Equal(t, "att_a", l.AttemptID)
	assert.Equal(t, 100, l.Leader.PID)
	assert.True(t, l.Leader.Script)
	assert.Equal(t, 4242, l.Leader.AgentPID)
	assert.ElementsMatch(t, []int{100, 101}, pids(l.Members))
}

// TestFindSkipsAGroupWhoseLeaderExited: a process left in a finished run's group is not a run.
func TestFindSkipsAGroupWhoseLeaderExited(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(fakeProc{pid: 101, ppid: 1, pgid: 100, env: task.MarkerEnv("tsk_a", "att_a", 4242), cmdline: []string{"sleep", "240"}})

	leftovers, err := fs.finder().Find()

	require.NoError(t, err)
	assert.Empty(t, leftovers)
}

func TestFindListsAnOlderAgentsTaskScriptInATaskScopeWithItsDescendants(t *testing.T) {
	fs := newFakeProcFS(t)
	scope := "0::/system.slice/hostlink-task-1223-5.scope\n"
	fs.add(fakeProc{pid: 200, ppid: 1, pgid: 1223, cmdline: []string{"/bin/sh", "-c", "/tmp/9_script.sh"}, cgroup: scope})
	fs.add(fakeProc{pid: 201, ppid: 200, pgid: 1223, cmdline: []string{"/bin/sh", "/tmp/9_script.sh"}, cgroup: scope})
	fs.add(fakeProc{pid: 202, ppid: 201, pgid: 1223, cmdline: []string{"sleep", "240"}, cgroup: scope})
	fs.add(fakeProc{pid: 300, ppid: 1, pgid: 300, cmdline: []string{"/bin/sh", "-c", "/tmp/7_script.sh"}, cgroup: "0::/system.slice/other.service\n"})

	leftovers, err := fs.finder().Find()

	require.NoError(t, err)
	require.Len(t, leftovers, 1, "a nested task script is part of its parent's run; a script outside a task scope is not a task")
	assert.False(t, leftovers[0].Marked)
	assert.Equal(t, 200, leftovers[0].Leader.PID)
	assert.ElementsMatch(t, []int{200, 201, 202}, pids(leftovers[0].Members))
}

func TestFindReadsACgroupV1Path(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(fakeProc{pid: 200, ppid: 1, pgid: 1223, cmdline: []string{"/bin/sh", "-c", "/tmp/9_script.sh"},
		cgroup: "12:pids:/system.slice/hostlink-task-1223-5.scope\n1:name=systemd:/system.slice/hostlink-task-1223-5.scope\n"})

	leftovers, err := fs.finder().Find()

	require.NoError(t, err)
	require.Len(t, leftovers, 1)
}

func TestFindSkipsItselfZombiesAndUnreadableProcesses(t *testing.T) {
	fs := newFakeProcFS(t)
	self := markedShell(1, "tsk_self", "att_self")
	fs.add(self)
	zombie := markedShell(100, "tsk_z", "att_z")
	zombie.state = "Z"
	fs.add(zombie)
	require.NoError(t, os.MkdirAll(filepath.Join(fs.root, "150"), 0o755))
	fs.write(filepath.Join(fs.root, "150"), "stat", "garbage")
	fs.write(fs.root, "self", "not a pid dir")

	leftovers, err := fs.finder().Find()

	require.NoError(t, err)
	assert.Empty(t, leftovers)
}

func TestFindFailsWhenProcCannotBeListed(t *testing.T) {
	finder := &Finder{ProcRoot: filepath.Join(t.TempDir(), "missing")}

	_, err := finder.Find()

	assert.Error(t, err)
}

func TestFindWithoutAProcFilesystemFindsNothing(t *testing.T) {
	leftovers, err := (&Finder{}).Find()

	require.NoError(t, err)
	assert.Empty(t, leftovers)
}

// TestAliveIsFalseForAReusedPid: the same pid with another start time is another process.
func TestAliveIsFalseForAReusedPid(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_a", "att_a"))
	leftovers, err := fs.finder().Find()
	require.NoError(t, err)
	require.Len(t, leftovers, 1)
	require.True(t, fs.finder().Alive(leftovers[0].Leader))

	reused := markedShell(100, "tsk_b", "att_b")
	reused.start = "2000"
	fs.add(reused)

	assert.False(t, fs.finder().Alive(leftovers[0].Leader))
}

// TestFindMatchesOnlyTheRunnersScriptName: a script a task started under another name is not
// the run's shell (R3-1).
func TestFindMatchesOnlyTheRunnersScriptName(t *testing.T) {
	fs := newFakeProcFS(t)
	other := markedShell(100, "tsk_a", "att_a")
	other.cmdline = []string{"/bin/sh", "/opt/x/start_script.sh"}
	fs.add(other)
	exact := markedShell(200, "tsk_b", "att_b")
	exact.cmdline = []string{"/bin/bash", "/var/tmp/2871652_script.sh"}
	fs.add(exact)
	scope := "0::/system.slice/hostlink-task-1223-5.scope\n"
	fs.add(fakeProc{pid: 300, ppid: 1, pgid: 1223, cmdline: []string{"nohup", "./run_script.sh"}, cgroup: scope})

	leftovers, err := fs.finder().Find()

	require.NoError(t, err)
	require.Len(t, leftovers, 1)
	assert.Equal(t, 200, leftovers[0].Leader.PID)
}

// TestFindSkipsAMarkedGroupNotLedByATaskScript: a daemon a task started with setsid carries the
// markers and leads its own group; it is not a run (R3-7).
func TestFindSkipsAMarkedGroupNotLedByATaskScript(t *testing.T) {
	fs := newFakeProcFS(t)
	daemon := markedShell(100, "tsk_done", "att_done")
	daemon.cmdline = []string{"/usr/sbin/some-daemon", "--foreground"}
	fs.add(daemon)

	leftovers, err := fs.finder().Find()

	require.NoError(t, err)
	assert.Empty(t, leftovers)
}

// TestGroupAliveCoversTheWholeGroup: a run whose script exited while its children run on is
// still alive; a reused group id with other markers is not the run (R3-5).
func TestGroupAliveCoversTheWholeGroup(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_a", "att_a"))
	leftovers, err := fs.finder().Find()
	require.NoError(t, err)
	require.Len(t, leftovers, 1)
	fs.add(fakeProc{pid: 150, ppid: 1, pgid: 100, env: task.MarkerEnv("tsk_a", "att_a", 4242), cmdline: []string{"sleep", "240"}})

	fs.remove(100)
	assert.True(t, fs.finder().groupAlive(leftovers[0]), "a child left in the run's group keeps it alive")

	fs.remove(150)
	fs.add(fakeProc{pid: 160, ppid: 1, pgid: 100, env: task.MarkerEnv("tsk_other", "att_other", 4242), cmdline: []string{"sleep", "1"}})
	assert.False(t, fs.finder().groupAlive(leftovers[0]))
}

func pids(procs []Process) []int {
	out := make([]int, 0, len(procs))
	for _, p := range procs {
		out = append(out, p.PID)
	}
	return out
}
