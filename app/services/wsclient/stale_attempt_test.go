package wsclient

import (
	"context"
	"errors"
	"testing"

	"hostlink/app/services/localtaskstore"
	"hostlink/internal/wsprotocol"
)

// TestQueuedAttemptDiscardedOnReconnectIsNotStarted: the attempt waits in the runner's queue when
// the server discards it on reconnect (it moved on: a new attempt, a terminal task, or another
// agent's lease). Its start is refused, no record is created, and the claim is dropped
// (selfhost #7814).
func TestQueuedAttemptDiscardedOnReconnectIsNotStarted(t *testing.T) {
	store := newClientTestStore(t)
	enqueuer := &fakeTaskEnqueuer{}
	conn := newFakeConn()
	client := newTestClient(t, &fakeDialer{conn: conn}, WithReceiptStore(store), WithTaskEnqueuer(enqueuer))
	ctx := context.Background()

	requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_1", "task-1", "attempt-1", "printf hi", 2)))
	requireWrittenType(t, conn, wsprotocol.TypeTaskReceived)
	requireNoError(t, client.applyHelloAckLocalState(wsprotocol.HelloAckPayload{
		DiscardedAttempts: []wsprotocol.DiscardedAttempt{{TaskID: "task-1", ExecutionAttemptID: "attempt-1", Reason: "stale_attempt"}},
	}))

	err := client.RecordStarted(ctx, localtaskstore.TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"})

	if !errors.Is(err, localtaskstore.ErrStaleAttempt) {
		t.Fatalf("RecordStarted = %v, want ErrStaleAttempt", err)
	}
	state, err := store.TaskState("task-1", "attempt-1")
	requireNoError(t, err)
	if state.Exists {
		t.Fatalf("record = %#v, want none for a discarded attempt", state)
	}
	if claims := client.claimCount(); claims != 0 {
		t.Fatalf("claims after the refused start = %d, want 0", claims)
	}
}

// TestRecordStartedOfAnUndeliveredAttemptCreatesItsRecord: a task the poll loop or a heartbeat
// handed the runner was never delivered over the WebSocket, so it has no record and no claim; its
// start still creates the running record.
func TestRecordStartedOfAnUndeliveredAttemptCreatesItsRecord(t *testing.T) {
	store := newClientTestStore(t)
	conn := newFakeConn()
	client := newTestClient(t, &fakeDialer{conn: conn}, WithReceiptStore(store))

	requireNoError(t, client.RecordStarted(context.Background(), localtaskstore.TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"}))

	state, err := store.TaskState("task-1", "attempt-1")
	requireNoError(t, err)
	if state.Status != localtaskstore.TaskStatusRunning {
		t.Fatalf("status = %q, want running", state.Status)
	}
}
