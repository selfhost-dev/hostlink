package localtaskstore

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func recordTestFinal(t *testing.T, store *Store, exitCode int) {
	t.Helper()
	require.NoError(t, store.RecordFinal(FinalResult{
		MessageID: "msg-final-1", TaskID: "task-1", ExecutionAttemptID: "attempt-1",
		Status: "failed", ExitCode: exitCode, Payload: `{"status":"failed","exit_code":3}`,
	}))
}

func requireTestState(t *testing.T, store *Store, status string, exitCode int) {
	t.Helper()
	state, err := store.TaskState("task-1", "attempt-1")
	require.NoError(t, err)
	require.Equal(t, status, state.Status)
	require.Equal(t, exitCode, state.ExitCode)
}

// TestAFinalRecordNeverMovesBackToRunning: a late start record, an adoption or output racing the
// final leaves the attempt ended, so a redelivery replays its final instead of answering
// task_started (selfhost #7814).
func TestAFinalRecordNeverMovesBackToRunning(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))
	recordTestFinal(t, store, 3)

	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))
	require.NoError(t, store.AppendOutputChunk(OutputChunk{
		MessageID: "msg-out-1", TaskID: "task-1", ExecutionAttemptID: "attempt-1",
		Stream: "stdout", Sequence: 1, Payload: "late", ByteCount: 4,
	}))
	require.NoError(t, store.markLocalOutputTruncated(store.db, "task-1", "attempt-1"))

	requireTestState(t, store, TaskStatusFinal, 3)
	state, err := store.TaskState("task-1", "attempt-1")
	require.NoError(t, err)
	require.True(t, state.LocalOutputTruncated, "flags still record what happened to the output")
}

// TestAnInterruptedRecordNeverMovesBackToRunning: no path runs an attempt again once it was
// interrupted (a redelivery replays the interrupted final).
func TestAnInterruptedRecordNeverMovesBackToRunning(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))
	_, _, err := store.MarkAttemptInterrupted("task-1", "attempt-1", AgentPanic)
	require.NoError(t, err)

	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))

	requireTestState(t, store, TaskStatusInterrupted, -1)
}

// TestTheFirstEndOfAnAttemptWins: a final recorded after the agent ended the attempt as
// interrupted leaves the interrupted status and exit code, which the server was already sent.
func TestTheFirstEndOfAnAttemptWins(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))
	_, _, err := store.MarkAttemptInterrupted("task-1", "attempt-1", AgentPanic)
	require.NoError(t, err)

	recordTestFinal(t, store, 3)

	requireTestState(t, store, TaskStatusInterrupted, -1)
}

func TestStateWritesMoveForwardAndRepeat(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	_, err := store.RecordReceived(TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"})
	require.NoError(t, err)

	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))
	requireTestState(t, store, TaskStatusRunning, 0)
	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))
	requireTestState(t, store, TaskStatusRunning, 0)
	recordTestFinal(t, store, 3)
	requireTestState(t, store, TaskStatusFinal, 3)
}
