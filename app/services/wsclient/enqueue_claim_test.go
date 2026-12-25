package wsclient

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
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

// TestRedeliveryAfterADeliveryTheRunnerDidNotQueueQueuesAgain: the runner held the task ID
// (another attempt, or the poll loop's copy), so the attempt was not queued and keeps no claim.
func TestRedeliveryAfterADeliveryTheRunnerDidNotQueueQueuesAgain(t *testing.T) {
	store := newClientTestStore(t)
	enqueuer := &fakeTaskEnqueuer{inFlight: 1}
	conn := newFakeConn()
	client := newTestClient(t, &fakeDialer{conn: conn}, WithReceiptStore(store), WithTaskEnqueuer(enqueuer))
	ctx := context.Background()

	for _, messageID := range []string{"msg_deliver_1", "msg_deliver_2", "msg_deliver_3"} {
		requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope(messageID, "task-1", "attempt-1", "printf hi", 2)))
		requireWrittenType(t, conn, wsprotocol.TypeTaskReceived)
	}
	if len(enqueuer.tasks()) != 2 {
		t.Fatalf("enqueue calls = %d, want the one not queued and one retry", len(enqueuer.tasks()))
	}
}

// TestReleasedRunThatNeverStartedIsQueuedOnRedelivery: the runner ended the run before it
// recorded the start (an early failure or a panic), so a redelivery queues the attempt again;
// once the start is recorded, a release does not let a redelivery queue it.
func TestReleasedRunThatNeverStartedIsQueuedOnRedelivery(t *testing.T) {
	store := newClientTestStore(t)
	enqueuer := &fakeTaskEnqueuer{}
	conn := newFakeConn()
	client := newTestClient(t, &fakeDialer{conn: conn}, WithReceiptStore(store), WithTaskEnqueuer(enqueuer))
	ctx := context.Background()
	receipt := localtaskstore.TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"}

	requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_1", "task-1", "attempt-1", "printf hi", 2)))
	requireWrittenType(t, conn, wsprotocol.TypeTaskReceived)
	client.ReleaseQueuedRun("task-1", "attempt-1")
	requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_2", "task-1", "attempt-1", "printf hi", 2)))
	requireWrittenType(t, conn, wsprotocol.TypeTaskReceived)
	if len(enqueuer.tasks()) != 2 {
		t.Fatalf("enqueue calls = %d, want the released attempt queued again", len(enqueuer.tasks()))
	}

	requireNoError(t, client.RecordStarted(ctx, receipt))
	client.ReleaseQueuedRun("task-1", "attempt-1")
	requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_3", "task-1", "attempt-1", "printf hi", 2)))
	requireWrittenType(t, conn, wsprotocol.TypeTaskStarted)
	if len(enqueuer.tasks()) != 2 {
		t.Fatalf("enqueue calls = %d, want no run after the start was recorded", len(enqueuer.tasks()))
	}
}

// TestRecordStartedDropsTheClaimAndStopsARequeue: the runner records the start before it
// launches the script (selfhost #7814).
func TestRecordStartedDropsTheClaimAndStopsARequeue(t *testing.T) {
	store := newClientTestStore(t)
	enqueuer := &fakeTaskEnqueuer{}
	conn := newFakeConn()
	client := newTestClient(t, &fakeDialer{conn: conn}, WithReceiptStore(store), WithTaskEnqueuer(enqueuer))
	ctx := context.Background()

	requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_1", "task-1", "attempt-1", "printf hi", 2)))
	requireWrittenType(t, conn, wsprotocol.TypeTaskReceived)
	requireNoError(t, client.RecordStarted(ctx, localtaskstore.TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"}))

	if claims := client.claimCount(); claims != 0 {
		t.Fatalf("claims after the start = %d, want 0", claims)
	}
	state, err := store.TaskState("task-1", "attempt-1")
	requireNoError(t, err)
	if state.Status != localtaskstore.TaskStatusRunning {
		t.Fatalf("status = %q, want running", state.Status)
	}
	requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_2", "task-1", "attempt-1", "printf hi", 2)))
	requireWrittenType(t, conn, wsprotocol.TypeTaskStarted)
	if len(enqueuer.tasks()) != 1 {
		t.Fatalf("enqueue calls = %d, want 1", len(enqueuer.tasks()))
	}
}

// TestRecordStartedWithLocalDeliveryOffRecordsNothing: like SendStarted, no local record is kept
// for a task that did not come over the WebSocket.
func TestRecordStartedWithLocalDeliveryOffRecordsNothing(t *testing.T) {
	store := newClientTestStore(t)
	client := newTestClient(t, &fakeDialer{conn: newFakeConn()}, WithReceiptStore(store), WithDeliveryEnabled(false))

	requireNoError(t, client.RecordStarted(context.Background(), localtaskstore.TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"}))

	state, err := store.TaskState("task-1", "attempt-1")
	requireNoError(t, err)
	if state.Exists {
		t.Fatalf("state = %#v, want no record", state)
	}
}

// TestConcurrentRedeliveriesRacingTheStartQueueOnce: every redelivery of a queued attempt sees
// either its claim or its running record, never neither. Run with -race: the claim map is read
// and written under enqueueMu only.
func TestConcurrentRedeliveriesRacingTheStartQueueOnce(t *testing.T) {
	store := newClientTestStore(t)
	enqueuer := &fakeTaskEnqueuer{}
	conn := newFakeConn()
	conn.writeCh = make(chan wsprotocol.Envelope, 64)
	client := newTestClient(t, &fakeDialer{conn: conn}, WithReceiptStore(store), WithTaskEnqueuer(enqueuer))
	ctx := context.Background()
	requireNoError(t, client.receiveTaskDeliver(ctx, conn, deliverEnvelope("msg_deliver_0", "task-1", "attempt-1", "printf hi", 2)))

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 1; i <= 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if err := client.receiveTaskDeliver(ctx, conn, deliverEnvelope(fmt.Sprintf("msg_deliver_%d", i), "task-1", "attempt-1", "printf hi", 2)); err != nil {
				t.Errorf("delivery %d: %v", i, err)
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if err := client.SendStarted(ctx, localtaskstore.TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"}); err != nil {
			t.Errorf("SendStarted: %v", err)
		}
	}()
	close(start)
	wg.Wait()

	if len(enqueuer.tasks()) != 1 {
		t.Fatalf("enqueue calls = %d, want 1", len(enqueuer.tasks()))
	}
	if claims := client.claimCount(); claims != 0 {
		t.Fatalf("claims after the start = %d, want 0", claims)
	}
}

func (c *Client) claimCount() int {
	c.enqueueMu.Lock()
	defer c.enqueueMu.Unlock()
	return len(c.enqueued)
}
