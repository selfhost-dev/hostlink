package localtaskstore

import (
	"testing"

	"hostlink/domain/task"

	"github.com/stretchr/testify/require"
)

func TestUnackedFinalAttemptsListsTheAttemptsWhoseFinalWaitsForAnAck(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	require.NoError(t, store.RecordFinal(FinalResult{
		MessageID: "msg-final-1", TaskID: "task-1", ExecutionAttemptID: "attempt-1",
		Status: "completed", Payload: `{"status":"completed","exit_code":0}`,
	}))
	require.NoError(t, store.RecordFinal(FinalResult{
		MessageID: "msg-final-2", TaskID: "task-2", ExecutionAttemptID: "attempt-2",
		Status: "completed", Payload: `{"status":"completed","exit_code":0}`,
	}))
	appendChunk(t, store, "msg-out-3", "task-3", 1, "output only")
	require.NoError(t, store.AckMessage("msg-final-2"))

	attempts, err := store.UnackedFinalAttempts()

	require.NoError(t, err)
	require.Equal(t, []task.RunningAttempt{{TaskID: "task-1", ExecutionAttemptID: "attempt-1"}}, attempts)
}

func TestUnackedFinalAttemptsListsTheNewestFirst(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	for _, attempt := range []string{"attempt-1", "attempt-2"} {
		require.NoError(t, store.RecordFinal(FinalResult{
			MessageID: "msg-final-" + attempt, TaskID: "task-1", ExecutionAttemptID: attempt,
			Status: "completed", Payload: `{"status":"completed","exit_code":0}`,
		}))
	}

	attempts, err := store.UnackedFinalAttempts()

	require.NoError(t, err)
	require.Equal(t, []task.RunningAttempt{
		{TaskID: "task-1", ExecutionAttemptID: "attempt-2"},
		{TaskID: "task-1", ExecutionAttemptID: "attempt-1"},
	}, attempts)
}
