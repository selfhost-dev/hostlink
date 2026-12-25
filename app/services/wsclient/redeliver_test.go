package wsclient

import (
	"context"
	"path/filepath"
	"testing"

	"hostlink/app/services/localtaskstore"
	"hostlink/internal/wsprotocol"
)

func TestRedeliveryAfterRestartStartsReceivedTaskOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "task_store.db")
	ctx := context.Background()

	before := openClientTestStoreAt(t, path)
	stopped := &fakeTaskEnqueuer{}
	beforeConn := newFakeConn()
	beforeClient := newTestClient(t, &fakeDialer{conn: beforeConn}, WithReceiptStore(before), WithTaskEnqueuer(stopped))
	requireNoError(t, beforeClient.receiveTaskDeliver(ctx, beforeConn, deliverEnvelope("msg_deliver_1", "task-1", "attempt-1", "printf hi", 2)))
	requireWrittenType(t, beforeConn, wsprotocol.TypeTaskReceived)
	if len(stopped.tasks()) != 1 {
		t.Fatalf("first process queued %d tasks, want 1", len(stopped.tasks()))
	}
	requireNoError(t, before.Close())

	store := openClientTestStoreAt(t, path)
	enqueuer := &fakeTaskEnqueuer{}
	conn := newFakeConn()
	client := newTestClient(t, &fakeDialer{conn: conn}, WithReceiptStore(store), WithResultOutbox(store), WithTaskEnqueuer(enqueuer))

	requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_2", "task-1", "attempt-1", "printf hi", 2)))
	requireWrittenType(t, conn, wsprotocol.TypeTaskReceived)
	requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_3", "task-1", "attempt-1", "printf hi", 2)))
	requireWrittenType(t, conn, wsprotocol.TypeTaskReceived)

	queued := enqueuer.tasks()
	if len(queued) != 1 {
		t.Fatalf("queued tasks after restart = %#v, want exactly one", queued)
	}
	if queued[0].ID != "task-1" || queued[0].ExecutionAttemptID != "attempt-1" || queued[0].Command != "printf hi" || queued[0].Priority != 2 {
		t.Fatalf("queued task = %#v", queued[0])
	}

	requireNoError(t, client.SendStarted(ctx, localtaskstore.TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"}))
	requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_4", "task-1", "attempt-1", "printf hi", 2)))
	requireWrittenType(t, conn, wsprotocol.TypeTaskStarted)

	requireNoError(t, store.RecordFinal(localtaskstore.FinalResult{
		MessageID:          "msg-final-1",
		TaskID:             "task-1",
		ExecutionAttemptID: "attempt-1",
		Status:             "completed",
		Payload:            `{"status":"completed","exit_code":0}`,
	}))
	requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_5", "task-1", "attempt-1", "printf hi", 2)))
	if final := conn.waitForWrite(t); final.Type != wsprotocol.TypeTaskFinal || final.MessageID != "msg-final-1" {
		t.Fatalf("redelivery of a finished task wrote %#v, want its final replayed", final)
	}
	if len(enqueuer.tasks()) != 1 {
		t.Fatalf("queued tasks = %#v, want the one run only", enqueuer.tasks())
	}
}

func TestDuplicateDeliveryWhileQueuedEnqueuesOnce(t *testing.T) {
	store := newClientTestStore(t)
	enqueuer := &fakeTaskEnqueuer{}
	conn := newFakeConn()
	client := newTestClient(t, &fakeDialer{conn: conn}, WithReceiptStore(store), WithTaskEnqueuer(enqueuer))
	ctx := context.Background()

	for _, messageID := range []string{"msg_deliver_1", "msg_deliver_2", "msg_deliver_3"} {
		requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope(messageID, "task-1", "attempt-1", "printf hi", 2)))
		requireWrittenType(t, conn, wsprotocol.TypeTaskReceived)
	}
	if len(enqueuer.tasks()) != 1 {
		t.Fatalf("queued tasks = %#v, want exactly one", enqueuer.tasks())
	}
}

func TestRedeliveryAfterFailedEnqueueQueuesAgain(t *testing.T) {
	store := newClientTestStore(t)
	enqueuer := &fakeTaskEnqueuer{enqueue: context.Canceled}
	conn := newFakeConn()
	client := newTestClient(t, &fakeDialer{conn: conn}, WithReceiptStore(store), WithTaskEnqueuer(enqueuer))
	ctx := context.Background()

	if err := client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_1", "task-1", "attempt-1", "printf hi", 2)); err == nil {
		t.Fatal("expected the enqueue error")
	}
	requireWrittenType(t, conn, wsprotocol.TypeTaskReceived)
	enqueuer.mu.Lock()
	enqueuer.enqueue = nil
	enqueuer.mu.Unlock()
	requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_2", "task-1", "attempt-1", "printf hi", 2)))
	requireWrittenType(t, conn, wsprotocol.TypeTaskReceived)
	if len(enqueuer.tasks()) != 2 {
		t.Fatalf("enqueue calls = %d, want the failed one and a retry", len(enqueuer.tasks()))
	}
}

func TestRedeliveryAfterRestartOfInterruptedTaskReplaysFinal(t *testing.T) {
	store := newClientTestStore(t)
	_, err := store.RecordReceived(localtaskstore.TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"})
	requireNoError(t, err)
	message, queued, err := store.MarkAttemptInterrupted("task-1", "attempt-1", localtaskstore.AgentPanic)
	requireNoError(t, err)
	if !queued {
		t.Fatal("interrupted final not queued")
	}
	enqueuer := &fakeTaskEnqueuer{}
	conn := newFakeConn()
	client := newTestClient(t, &fakeDialer{conn: conn}, WithReceiptStore(store), WithResultOutbox(store), WithTaskEnqueuer(enqueuer))

	requireNoError(t, client.receiveTaskDeliver(context.Background(), conn, deliverEnvelope("msg_deliver", "task-1", "attempt-1", "printf hi", 2)))
	if final := conn.waitForWrite(t); final.Type != wsprotocol.TypeTaskFinal || final.MessageID != message.MessageID {
		t.Fatalf("redelivery of an interrupted task wrote %#v, want its final replayed", final)
	}
	if len(enqueuer.tasks()) != 0 {
		t.Fatalf("queued tasks = %#v, want none", enqueuer.tasks())
	}
}

func openClientTestStoreAt(t *testing.T, path string) *localtaskstore.Store {
	t.Helper()
	store, err := localtaskstore.New(localtaskstore.Config{
		Path:                 path,
		SpoolCapBytes:        1024 * 1024,
		TerminalReserveBytes: 1024,
	})
	if err != nil {
		t.Fatalf("open local task store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func requireWrittenType(t *testing.T, conn *fakeConn, want wsprotocol.MessageType) {
	t.Helper()
	if got := conn.waitForWrite(t); got.Type != want {
		t.Fatalf("written envelope = %#v, want type %q", got, want)
	}
}
