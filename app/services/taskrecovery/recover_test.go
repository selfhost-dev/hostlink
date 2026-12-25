package taskrecovery

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hostlink/app/jobs/taskjob"
	"hostlink/app/services/localtaskstore"
	"hostlink/app/services/taskreporter"
	"hostlink/domain/task"
)

var fastOptions = Options{KillTimeout: 200 * time.Millisecond, PollInterval: time.Millisecond}

func newStore(t *testing.T) *localtaskstore.Store {
	t.Helper()
	store, err := localtaskstore.New(localtaskstore.Config{
		Path:                 filepath.Join(t.TempDir(), "task_store.db"),
		SpoolCapBytes:        1024 * 1024,
		TerminalReserveBytes: 1024,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func status(t *testing.T, store *localtaskstore.Store, taskID, attemptID string) string {
	t.Helper()
	state, err := store.TaskState(taskID, attemptID)
	require.NoError(t, err)
	return state.Status
}

// TestRecoverAdoptsARunningTaskThatSurvivedTheRestart: the record stays running (it is not
// interrupted while its process lives) and nothing is killed (selfhost #7778).
func TestRecoverAdoptsARunningTaskThatSurvivedTheRestart(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_live", "att_live"))
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_live", "att_live"))
	require.NoError(t, store.RecordStarted("tsk_gone", "att_gone"))

	result, err := Recover(store, fs.finder(), fastOptions)

	require.NoError(t, err)
	require.Len(t, result.Adopted, 1)
	assert.Equal(t, "tsk_live", result.Adopted[0].TaskID)
	assert.Empty(t, fs.killed())
	assert.Equal(t, localtaskstore.TaskStatusRunning, status(t, store, "tsk_live", "att_live"))
	assert.Equal(t, localtaskstore.TaskStatusInterrupted, status(t, store, "tsk_gone", "att_gone"), "a record with no live process is ended as before")
	assert.Equal(t, "", result.SnapshotGate()())
}

func TestRecoverAdoptsAReceivedTaskWhoseProcessStartedAndRecordsItStarted(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_live", "att_live"))
	store := newStore(t)
	_, err := store.RecordReceived(localtaskstore.TaskReceipt{TaskID: "tsk_live", ExecutionAttemptID: "att_live"})
	require.NoError(t, err)

	result, err := Recover(store, fs.finder(), fastOptions)

	require.NoError(t, err)
	require.Len(t, result.Adopted, 1)
	assert.Equal(t, localtaskstore.TaskStatusRunning, status(t, store, "tsk_live", "att_live"))
}

// TestRecoverKillsALiveRunWhenTheStoreWasWiped: an unlisted live run would be released and run
// twice, so it is killed before the hello may claim a complete snapshot.
func TestRecoverKillsALiveRunWhenTheStoreWasWiped(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_orphan", "att_orphan"))
	fs.add(fakeProc{pid: 101, ppid: 100, pgid: 100, env: task.MarkerEnv("tsk_orphan", "att_orphan", 4242), cmdline: []string{"sleep", "240"}})

	result, err := Recover(newStore(t), fs.finder(), fastOptions)

	require.NoError(t, err)
	assert.Empty(t, result.Adopted)
	assert.Contains(t, fs.killed(), -100, "the run's process group is killed")
	assert.False(t, fs.exists(100))
	assert.False(t, fs.exists(101))
	assert.Empty(t, result.Unresolved)
	assert.Equal(t, "", result.SnapshotGate()())
}

func TestRecoverKillsALiveRunThatMatchesAnEndedRecord(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_a", "att_a"))
	store := newStore(t)
	require.NoError(t, store.RecordFinal(localtaskstore.FinalResult{
		MessageID: "msg-final", TaskID: "tsk_a", ExecutionAttemptID: "att_a", Status: "completed", Payload: `{"status":"completed"}`,
	}))

	result, err := Recover(store, fs.finder(), fastOptions)

	require.NoError(t, err)
	assert.Empty(t, result.Adopted)
	assert.False(t, fs.exists(100))
}

// TestRecoverWithholdsTheSnapshotWhileAKilledRunLives: a run that survives SIGKILL blocks the
// complete-snapshot claim until it is gone.
func TestRecoverWithholdsTheSnapshotWhileAKilledRunLives(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_orphan", "att_orphan"))
	fs.stubborn[100] = true

	result, err := Recover(newStore(t), fs.finder(), fastOptions)

	require.NoError(t, err)
	assert.Equal(t, []int{100}, pids(result.Unresolved))
	gate := result.SnapshotGate()
	assert.Equal(t, "leftover_task_alive", gate())

	fs.remove(100)
	assert.Equal(t, "", gate())
}

// TestRecoverAfterAFailedScanWithholdsTheSnapshotAndEndsRecordsAsBefore: nothing is known about
// leftover runs, so no complete snapshot; running records are ended as interrupted, which the
// server fails rather than requeues.
func TestRecoverAfterAFailedScanWithholdsTheSnapshotAndEndsRecordsAsBefore(t *testing.T) {
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_a", "att_a"))
	finder := &Finder{ProcRoot: filepath.Join(t.TempDir(), "missing")}

	result, err := Recover(store, finder, fastOptions)

	require.NoError(t, err)
	require.Error(t, result.ScanErr)
	assert.Equal(t, "leftover_scan_failed", result.SnapshotGate()())
	assert.Equal(t, localtaskstore.TaskStatusInterrupted, status(t, store, "tsk_a", "att_a"))
}

// TestRecoverLeavesAMarkedProcessThatIsNotATaskScriptAlone: a daemon a task started carries the
// markers too; it is not a run and must not be killed.
func TestRecoverLeavesAMarkedProcessThatIsNotATaskScriptAlone(t *testing.T) {
	fs := newFakeProcFS(t)
	daemon := markedShell(100, "tsk_done", "att_done")
	daemon.cmdline = []string{"/usr/sbin/some-daemon", "--foreground"}
	fs.add(daemon)

	result, err := Recover(newStore(t), fs.finder(), fastOptions)

	require.NoError(t, err)
	assert.Empty(t, fs.killed())
	assert.True(t, fs.exists(100))
	assert.Equal(t, "", result.SnapshotGate()())
}

func TestRecoverKillsAnOlderAgentsTaskScriptAndItsDescendants(t *testing.T) {
	fs := newFakeProcFS(t)
	scope := "0::/system.slice/hostlink-task-1223-5.scope\n"
	fs.add(fakeProc{pid: 200, ppid: 1, pgid: 1223, cmdline: []string{"/bin/sh", "-c", "/tmp/9_script.sh"}, cgroup: scope})
	fs.add(fakeProc{pid: 202, ppid: 200, pgid: 1223, cmdline: []string{"sleep", "240"}, cgroup: scope})
	fs.add(fakeProc{pid: 900, ppid: 1, pgid: 1223, cmdline: []string{"/usr/sbin/daemon"}, cgroup: scope})

	result, err := Recover(nil, fs.finder(), fastOptions)

	require.NoError(t, err)
	assert.False(t, fs.exists(200))
	assert.False(t, fs.exists(202))
	assert.True(t, fs.exists(900), "a process in the scope that is not the script's descendant is left alone")
	assert.NotContains(t, fs.killed(), -1223, "an unmarked run shares its group with the old agent; only its tree is killed")
	assert.Empty(t, result.Unresolved)
}

// TestRecoverAdoptsTheTaskScriptWhenTwoGroupsCarryTheSameAttempt: the script's group is the
// run; the other (a setsid'd child) is neither adopted twice nor killed.
func TestRecoverAdoptsTheTaskScriptWhenTwoGroupsCarryTheSameAttempt(t *testing.T) {
	fs := newFakeProcFS(t)
	child := markedShell(90, "tsk_live", "att_live")
	child.cmdline = []string{"worker"}
	fs.add(child)
	fs.add(markedShell(100, "tsk_live", "att_live"))
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_live", "att_live"))

	result, err := Recover(store, fs.finder(), fastOptions)

	require.NoError(t, err)
	require.Len(t, result.Adopted, 1)
	assert.Equal(t, 100, result.Adopted[0].Leader.PID)
	assert.Empty(t, fs.killed())
}

func TestAdoptedRunWaitReturnsWhenTheLeaderExitsOrOnCancel(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_live", "att_live"))
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_live", "att_live"))
	result, err := Recover(store, fs.finder(), fastOptions)
	require.NoError(t, err)
	runs := result.AdoptedRuns()
	require.Len(t, runs, 1)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, runs[0].Wait(ctx), context.Canceled)

	fs.remove(100)
	assert.NoError(t, runs[0].Wait(context.Background()))
}

// TestRestartWithARunningTaskAdoptsItAndReportsItsFinalOnce: end to end through the task
// runner, with the real store: listed while it runs, never interrupted while it lives, one
// interrupted final once it exits (selfhost #7778).
func TestRestartWithARunningTaskAdoptsItAndReportsItsFinalOnce(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_live", "att_live"))
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_live", "att_live"))

	result, err := Recover(store, fs.finder(), fastOptions)
	require.NoError(t, err)
	job := taskjob.NewJobWithConf(taskjob.TaskJobConfig{Trigger: func(ctx context.Context, fn func() error) {}})
	job.Adopt(result.AdoptedRuns())
	channel := &storeFinalizer{store: store}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		job.Shutdown()
	}()
	job.Register(ctx, noFetcher{}, &recordingReporter{}, channel)

	assert.Equal(t, []task.RunningAttempt{{TaskID: "tsk_live", ExecutionAttemptID: "att_live"}}, job.RunningTasks())
	assert.Equal(t, localtaskstore.TaskStatusRunning, status(t, store, "tsk_live", "att_live"))

	fs.remove(100)
	require.Eventually(t, func() bool { return len(job.RunningTasks()) == 0 }, 5*time.Second, time.Millisecond)

	assert.Equal(t, 1, channel.calls())
	assert.Equal(t, localtaskstore.TaskStatusInterrupted, status(t, store, "tsk_live", "att_live"))
	messages, err := store.UnackedMessages()
	require.NoError(t, err)
	require.Len(t, messages, 1)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(messages[0].Payload), &payload))
	assert.Equal(t, localtaskstore.AdoptedRunError, payload["error"])
}

// storeFinalizer is a result channel that finalizes through the store, as the WebSocket client
// does.
type storeFinalizer struct {
	store *localtaskstore.Store
	mu    sync.Mutex
	n     int
}

func (s *storeFinalizer) SendStarted(context.Context, localtaskstore.TaskReceipt) error { return nil }
func (s *storeFinalizer) SendOutput(context.Context, localtaskstore.OutputChunk) error  { return nil }
func (s *storeFinalizer) SendFinal(context.Context, localtaskstore.FinalResult) error {
	return errors.New("not used")
}

func (s *storeFinalizer) FinalizeAbandonedRun(ctx context.Context, taskID, executionAttemptID, reason string) error {
	s.mu.Lock()
	s.n++
	s.mu.Unlock()
	_, _, err := s.store.MarkAttemptInterrupted(taskID, executionAttemptID, reason)
	return err
}

func (s *storeFinalizer) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

type noFetcher struct{}

func (noFetcher) Fetch() ([]task.Task, error) { return nil, nil }

type recordingReporter struct {
	mu      sync.Mutex
	results []*taskreporter.TaskResult
}

func (r *recordingReporter) Report(taskID string, result *taskreporter.TaskResult) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.results = append(r.results, result)
	return nil
}
