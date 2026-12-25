package localtaskstore

import (
	"encoding/json"
	"testing"

	"hostlink/domain/task"

	"github.com/stretchr/testify/require"
)

func TestMarkAttemptInterruptedEndsARunningRecordAndQueuesItsFinal(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))

	message, queued, err := store.MarkAttemptInterrupted("task-1", "attempt-1", AgentPanic)

	require.NoError(t, err)
	require.True(t, queued)
	require.Equal(t, OutboxMessageTypeFinal, message.Type)
	require.Equal(t, "task-1", message.TaskID)
	require.Equal(t, "attempt-1", message.ExecutionAttemptID)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(message.Payload), &payload))
	require.Equal(t, "interrupted", payload["status"])
	require.Equal(t, float64(-1), payload["exit_code"])
	require.Equal(t, AbandonedRunError, payload["error"])
	require.Equal(t, "agent_panic", payload["interrupt_reason"])

	state, err := store.TaskState("task-1", "attempt-1")
	require.NoError(t, err)
	require.Equal(t, TaskStatusInterrupted, state.Status)

	snapshot, err := store.Snapshot()
	require.NoError(t, err)
	require.Nil(t, snapshot.RunningTask, "an interrupted attempt is no longer named as running")
	require.Len(t, snapshot.UnackedFinals, 1)
	require.Equal(t, "interrupted", snapshot.UnackedFinals[0].Status)
	require.Equal(t, "agent_panic", snapshot.UnackedFinals[0].InterruptReason, "the hello's unacked_finals carry it too")
}

func TestMarkAttemptInterruptedEndsAReceivedRecord(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	_, err := store.RecordReceived(TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"})
	require.NoError(t, err)

	_, queued, err := store.MarkAttemptInterrupted("task-1", "attempt-1", AgentPanic)

	require.NoError(t, err)
	require.True(t, queued)
	snapshot, err := store.Snapshot()
	require.NoError(t, err)
	require.Empty(t, snapshot.ReceivedNotStarted)
}

func TestMarkAttemptInterruptedLeavesAFinalRecordAlone(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	require.NoError(t, store.RecordFinal(FinalResult{
		MessageID: "msg-final-1", TaskID: "task-1", ExecutionAttemptID: "attempt-1",
		Status: "completed", Payload: `{"status":"completed","exit_code":0}`,
	}))

	_, queued, err := store.MarkAttemptInterrupted("task-1", "attempt-1", AgentPanic)

	require.NoError(t, err)
	require.False(t, queued)
	state, err := store.TaskState("task-1", "attempt-1")
	require.NoError(t, err)
	require.Equal(t, TaskStatusFinal, state.Status)
	messages, err := store.UnackedMessages()
	require.NoError(t, err)
	require.Len(t, messages, 1)
}

func TestMarkAttemptInterruptedTouchesOnlyTheNamedAttempt(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))
	require.NoError(t, store.RecordStarted("task-2", "attempt-2"))

	_, queued, err := store.MarkAttemptInterrupted("task-1", "attempt-1", AgentPanic)
	require.NoError(t, err)
	require.True(t, queued)

	state, err := store.TaskState("task-2", "attempt-2")
	require.NoError(t, err)
	require.Equal(t, TaskStatusRunning, state.Status)
}

func TestMarkAttemptInterruptedOfAnUnknownAttemptDoesNothing(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)

	_, queued, err := store.MarkAttemptInterrupted("task-1", "attempt-1", AgentPanic)

	require.NoError(t, err)
	require.False(t, queued)
	messages, err := store.UnackedMessages()
	require.NoError(t, err)
	require.Empty(t, messages)
}

func TestMarkAttemptInterruptedIsIdempotent(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))

	_, first, err := store.MarkAttemptInterrupted("task-1", "attempt-1", AgentPanic)
	require.NoError(t, err)
	_, second, err := store.MarkAttemptInterrupted("task-1", "attempt-1", AgentPanic)
	require.NoError(t, err)

	require.True(t, first)
	require.False(t, second)
	messages, err := store.UnackedMessages()
	require.NoError(t, err)
	require.Len(t, messages, 1)
}

// TestMarkInterruptedRunningTasksPayloadIsUnchanged: the startup path's final is the same bytes
// it always was.
func TestMarkInterruptedRunningTasksPayloadIsUnchanged(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))

	require.NoError(t, store.MarkInterruptedRunningTasks())

	messages, err := store.UnackedMessages()
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Equal(t, `{"status":"interrupted","exit_code":-1,"output_truncated":false,"error_truncated":false}`, messages[0].Payload)
}

func TestMarkAttemptInterruptedCarriesTheReason(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))

	message, queued, err := store.MarkAttemptInterrupted("task-1", "attempt-1", AdoptedRunOutputLost)

	require.NoError(t, err)
	require.True(t, queued)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(message.Payload), &payload))
	require.Equal(t, AdoptedRunError, payload["error"])
	require.Equal(t, "adopted_run_output_lost", payload["interrupt_reason"])
}

// TestMarkInterruptedRunningTasksExceptLeavesAnAdoptedRunRunning: a run whose process is still
// alive after an agent restart must not be finalized (selfhost #7778).
func TestMarkInterruptedRunningTasksExceptLeavesAnAdoptedRunRunning(t *testing.T) {
	store := newTestStore(t, 1024*1024, 1024)
	require.NoError(t, store.RecordStarted("task-1", "attempt-1"))
	require.NoError(t, store.RecordStarted("task-2", "attempt-2"))

	require.NoError(t, store.MarkInterruptedRunningTasksExcept([]task.RunningAttempt{{TaskID: "task-1", ExecutionAttemptID: "attempt-1"}}))

	kept, err := store.TaskState("task-1", "attempt-1")
	require.NoError(t, err)
	require.Equal(t, TaskStatusRunning, kept.Status)
	ended, err := store.TaskState("task-2", "attempt-2")
	require.NoError(t, err)
	require.Equal(t, TaskStatusInterrupted, ended.Status)
	messages, err := store.UnackedMessages()
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Equal(t, "task-2", messages[0].TaskID)
}
