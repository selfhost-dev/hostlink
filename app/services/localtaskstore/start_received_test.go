package localtaskstore

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStartReceivedMovesAReceivedRecordToRunning(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	_, err := store.RecordReceived(TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"})
	require.NoError(t, err)

	started, err := store.StartReceived("task-1", "attempt-1")

	require.NoError(t, err)
	require.True(t, started)
	state, err := store.TaskState("task-1", "attempt-1")
	require.NoError(t, err)
	require.Equal(t, TaskStatusRunning, state.Status)
}

// TestStartReceivedRefusesADiscardedAttempt: the server discarded the attempt on reconnect, so
// a copy still queued must not run, and no record is created for it (selfhost #7814).
func TestStartReceivedRefusesADiscardedAttempt(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	_, err := store.RecordReceived(TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"})
	require.NoError(t, err)
	require.NoError(t, store.DiscardReceived("task-1", "attempt-1"))

	started, err := store.StartReceived("task-1", "attempt-1")

	require.NoError(t, err)
	require.False(t, started)
	state, err := store.TaskState("task-1", "attempt-1")
	require.NoError(t, err)
	require.False(t, state.Exists, "a refused start creates no record")
}

func TestStartReceivedRefusesARecordPastReceived(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	require.NoError(t, store.RecordStarted("task-1", "running"))
	require.NoError(t, store.RecordFinal(FinalResult{
		MessageID: "msg-final-1", TaskID: "task-1", ExecutionAttemptID: "final",
		Status: "completed", Payload: `{"status":"completed","exit_code":0}`,
	}))

	for _, attempt := range []string{"running", "final"} {
		started, err := store.StartReceived("task-1", attempt)
		require.NoError(t, err)
		require.False(t, started, attempt)
	}
}

// TestDiscardReceivedLeavesAStartedRecordAlone: the server discards the attempts the hello listed
// as received; one that started since keeps its record, so its run's start and final are not
// lost and a later start never recreates it.
func TestDiscardReceivedLeavesAStartedRecordAlone(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	_, err := store.RecordReceived(TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"})
	require.NoError(t, err)
	started, err := store.StartReceived("task-1", "attempt-1")
	require.NoError(t, err)
	require.True(t, started)

	require.NoError(t, store.DiscardReceived("task-1", "attempt-1"))

	state, err := store.TaskState("task-1", "attempt-1")
	require.NoError(t, err)
	require.True(t, state.Exists)
	require.Equal(t, TaskStatusRunning, state.Status)
}
