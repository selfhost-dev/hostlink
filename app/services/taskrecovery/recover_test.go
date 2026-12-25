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

var fastOptions = Options{PollInterval: time.Millisecond}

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
// interrupted while its process lives) and the snapshot claim is allowed (selfhost #7778).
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
	assert.True(t, result.Adopted[0].Matched)
	assert.True(t, fs.exists(100))
	assert.Equal(t, localtaskstore.TaskStatusRunning, status(t, store, "tsk_live", "att_live"))
	assert.Equal(t, localtaskstore.TaskStatusInterrupted, status(t, store, "tsk_gone", "att_gone"), "a record with no live process is ended as before")
	assert.Equal(t, "", result.SnapshotGate()())
	assert.Equal(t, "", result.ReportGate()())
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
	assert.True(t, result.Adopted[0].Matched)
	assert.Equal(t, localtaskstore.TaskStatusRunning, status(t, store, "tsk_live", "att_live"))
}

// TestRecoverAdoptsAMarkedRunWithNoRecordAndWithholdsTheSnapshotWhileItLives: a wiped store,
// or local delivery off. The run is not killed; it is adopted by its markers, a running record
// is created, and the hello claims no complete snapshot until it exits.
func TestRecoverAdoptsAMarkedRunWithNoRecordAndWithholdsTheSnapshotWhileItLives(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_orphan", "att_orphan"))
	store := newStore(t)

	result, err := Recover(store, fs.finder(), fastOptions)

	require.NoError(t, err)
	require.Len(t, result.Adopted, 1)
	assert.False(t, result.Adopted[0].Matched)
	assert.True(t, fs.exists(100), "never killed")
	assert.Equal(t, localtaskstore.TaskStatusRunning, status(t, store, "tsk_orphan", "att_orphan"), "a running record is created for its final")
	gate := result.SnapshotGate()
	assert.Equal(t, "leftover_task_alive", gate())
	assert.Equal(t, "", result.ReportGate()(), "it is listed by its markers, so heartbeats still report")

	fs.remove(100)
	assert.Equal(t, "", gate())
}

// TestRecoverWithoutAStoreAdoptsByMarkersAndWithholdsTheSnapshot: nothing can be recorded, so
// the claim stays withheld while the run lives.
func TestRecoverWithoutAStoreAdoptsByMarkersAndWithholdsTheSnapshot(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_orphan", "att_orphan"))

	result, err := Recover(nil, fs.finder(), fastOptions)

	require.NoError(t, err)
	require.Len(t, result.Adopted, 1)
	assert.Equal(t, "leftover_task_alive", result.SnapshotGate()())
}

func TestRecoverAdoptsALiveRunWhoseRecordEndedWithoutTouchingTheRecord(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_a", "att_a"))
	store := newStore(t)
	require.NoError(t, store.RecordFinal(localtaskstore.FinalResult{
		MessageID: "msg-final", TaskID: "tsk_a", ExecutionAttemptID: "att_a", Status: "completed", Payload: `{"status":"completed"}`,
	}))

	result, err := Recover(store, fs.finder(), fastOptions)

	require.NoError(t, err)
	require.Len(t, result.Adopted, 1)
	assert.False(t, result.Adopted[0].Matched)
	assert.True(t, fs.exists(100))
	assert.Equal(t, localtaskstore.TaskStatusFinal, status(t, store, "tsk_a", "att_a"))
}

// TestRecoverAfterAFailedScanWithholdsTheSnapshotAndTheReportAndEndsRecordsAsBefore: nothing is
// known about leftover runs: no complete snapshot, no heartbeat report (every lease is renewed);
// running records are ended as interrupted, which the server fails rather than requeues.
func TestRecoverAfterAFailedScanWithholdsTheSnapshotAndTheReportAndEndsRecordsAsBefore(t *testing.T) {
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_a", "att_a"))
	finder := &Finder{ProcRoot: filepath.Join(t.TempDir(), "missing")}

	result, err := Recover(store, finder, fastOptions)

	require.NoError(t, err)
	require.Error(t, result.ScanErr)
	assert.Equal(t, "leftover_scan_failed", result.SnapshotGate()())
	assert.Equal(t, "leftover_scan_failed", result.ReportGate()())
	assert.Equal(t, localtaskstore.TaskStatusInterrupted, status(t, store, "tsk_a", "att_a"))
}

// TestRecoverAfterAnUpgradeFromAnUnmarkedAgentKillsNothingAndWithholdsUntilTheRunsExit: an
// older agent's runs carry no markers, so they cannot be listed. They are left running; the
// hello claims no complete snapshot, heartbeats carry no running_tasks, and no running record
// is ended until they have exited; then the deferred records are finalized once.
func TestRecoverAfterAnUpgradeFromAnUnmarkedAgentKillsNothingAndWithholdsUntilTheRunsExit(t *testing.T) {
	fs := newFakeProcFS(t)
	scope := "0::/system.slice/hostlink-task-1223-5.scope\n"
	fs.add(fakeProc{pid: 200, ppid: 1, pgid: 1223, cmdline: []string{"/bin/sh", "-c", "/tmp/9_script.sh"}, cgroup: scope})
	fs.add(fakeProc{pid: 202, ppid: 200, pgid: 1223, cmdline: []string{"sleep", "240"}, cgroup: scope})
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_old", "att_old"))

	result, err := Recover(store, fs.finder(), fastOptions)

	require.NoError(t, err)
	require.Len(t, result.Unmatched, 1)
	assert.True(t, fs.exists(200))
	assert.True(t, fs.exists(202))
	assert.Equal(t, localtaskstore.TaskStatusRunning, status(t, store, "tsk_old", "att_old"), "not ended while an unmatched run lives")
	assert.Equal(t, []task.RunningAttempt{{TaskID: "tsk_old", ExecutionAttemptID: "att_old"}}, result.Deferred)
	snapshotGate, reportGate := result.SnapshotGate(), result.ReportGate()
	assert.Equal(t, "leftover_task_alive", snapshotGate())
	assert.Equal(t, "leftover_task_alive", reportGate())

	job, channel, stop := runAdopted(t, store, result)
	defer stop()
	assert.Equal(t, []task.RunningAttempt{{TaskID: "tsk_old", ExecutionAttemptID: "att_old"}}, job.RunningTasks())

	fs.remove(200)
	assert.Equal(t, "leftover_task_alive", snapshotGate(), "its child still runs")
	fs.remove(202)
	assert.Equal(t, "", snapshotGate())
	assert.Equal(t, "", reportGate())
	require.Eventually(t, func() bool { return len(job.RunningTasks()) == 0 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, 1, channel.calls())
	assert.Equal(t, localtaskstore.TaskStatusInterrupted, status(t, store, "tsk_old", "att_old"))
}

// snapshotFailingStore is the real store whose Snapshot fails.
type snapshotFailingStore struct {
	*localtaskstore.Store
}

func (snapshotFailingStore) Snapshot() (localtaskstore.Snapshot, error) {
	return localtaskstore.Snapshot{}, errors.New("database is locked")
}

// TestRecoverEndsRecordsItCouldNotReadOnceTheOldRunsExit: with an older agent's run alive and the
// running records unreadable, nothing is ended at startup and nothing is left running forever
// (R4-7).
func TestRecoverEndsRecordsItCouldNotReadOnceTheOldRunsExit(t *testing.T) {
	fs := newFakeProcFS(t)
	scope := "0::/system.slice/hostlink-task-1223-5.scope\n"
	fs.add(fakeProc{pid: 200, ppid: 1, pgid: 1223, cmdline: []string{"/bin/sh", "-c", "/tmp/9_script.sh"}, cgroup: scope})
	fs.add(pipedShell(100, "tsk_live", "att_live"))
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_old", "att_old"))
	require.NoError(t, store.RecordStarted("tsk_live", "att_live"))

	result, err := Recover(snapshotFailingStore{store}, fs.finder(), fastOptions)
	require.NoError(t, err)
	assert.Empty(t, result.Deferred)
	assert.Equal(t, localtaskstore.TaskStatusRunning, status(t, store, "tsk_old", "att_old"))
	done := make(chan struct{})
	go func() {
		result.EndRecordsAfterOldRuns(context.Background())
		close(done)
	}()

	fs.remove(200)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("records not ended after the old run exited")
	}
	assert.Equal(t, localtaskstore.TaskStatusInterrupted, status(t, store, "tsk_old", "att_old"))
	assert.Equal(t, localtaskstore.TaskStatusRunning, status(t, store, "tsk_live", "att_live"), "an adopted run still alive keeps its record")
}

func TestAdoptedRunWaitCoversTheGroupAndReturnsOnCancel(t *testing.T) {
	fs := newFakeProcFS(t)
	fs.add(markedShell(100, "tsk_live", "att_live"))
	fs.add(fakeProc{pid: 101, ppid: 100, pgid: 100, env: task.MarkerEnv("tsk_live", "att_live", 4242), cmdline: []string{"sleep", "240"}})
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
	short, cancelShort := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelShort()
	assert.ErrorIs(t, runs[0].Wait(short), context.DeadlineExceeded, "its child keeps the run alive")

	fs.remove(101)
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
	job, channel, stop := runAdopted(t, store, result)
	defer stop()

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
	assert.Equal(t, "adopted_run_output_lost", payload["interrupt_reason"])
}

func runAdopted(t *testing.T, store *localtaskstore.Store, result Result) (*taskjob.TaskJob, *storeFinalizer, func()) {
	t.Helper()
	job := taskjob.NewJobWithConf(taskjob.TaskJobConfig{Trigger: func(ctx context.Context, fn func() error) {}})
	job.Adopt(result.AdoptedRuns())
	channel := &storeFinalizer{store: store}
	ctx, cancel := context.WithCancel(context.Background())
	job.Register(ctx, noFetcher{}, &recordingReporter{}, channel)
	return job, channel, func() {
		cancel()
		job.Shutdown()
	}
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

func (s *storeFinalizer) FinalizeAbandonedRun(ctx context.Context, taskID, executionAttemptID string, why localtaskstore.Interruption) (localtaskstore.FinalOutcome, error) {
	s.mu.Lock()
	s.n++
	s.mu.Unlock()
	_, queued, err := s.store.MarkAttemptInterrupted(taskID, executionAttemptID, why)
	if !queued {
		return localtaskstore.FinalNotQueued, err
	}
	return localtaskstore.FinalQueuedForWebSocket, err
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
