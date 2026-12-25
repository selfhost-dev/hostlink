package wsclient

import (
	"context"
	"hostlink/app/services/localtaskstore"
	"path/filepath"
	"testing"

	"hostlink/internal/wsprotocol"
)

func TestClientReceivesTaskDeliverStoresAcksAndQueues(t *testing.T) {
	store := newClientTestStore(t)
	enqueuer := &fakeTaskEnqueuer{}
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithReceiptStore(store), WithTaskEnqueuer(enqueuer))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelope(hello.MessageID)
	conn.readCh <- deliverEnvelope("msg_deliver", "task-1", "attempt-1", "printf hi", 2)

	received := conn.waitForWrite(t)
	if received.Type != wsprotocol.TypeTaskReceived {
		t.Fatalf("received type = %q, want %q", received.Type, wsprotocol.TypeTaskReceived)
	}
	if received.TaskID != "task-1" || received.ExecutionAttemptID != "attempt-1" {
		t.Fatalf("received envelope = %#v", received)
	}
	state, err := store.TaskState("task-1", "attempt-1")
	requireNoError(t, err)
	if !state.Exists || state.Status != localtaskstore.TaskStatusReceived {
		t.Fatalf("state = %#v", state)
	}
	waitFor(t, func() bool { return len(enqueuer.tasks()) == 1 }, "task to be queued")
	queued := enqueuer.tasks()[0]
	if queued.ID != "task-1" || queued.ExecutionAttemptID != "attempt-1" || queued.Command != "printf hi" || queued.Priority != 2 {
		t.Fatalf("queued task = %#v", queued)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientSendStartedPersistsRunningStateAndSendsStarted(t *testing.T) {
	store := newClientTestStore(t)
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithReceiptStore(store))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelope(hello.MessageID)
	waitFor(t, func() bool { return client.IsActive() }, "client to become active")
	requireNoError(t, client.SendStarted(context.Background(), localtaskstore.TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"}))

	started := conn.waitForWrite(t)
	if started.Type != wsprotocol.TypeTaskStarted {
		t.Fatalf("started type = %q", started.Type)
	}
	state, err := store.TaskState("task-1", "attempt-1")
	requireNoError(t, err)
	if state.Status != localtaskstore.TaskStatusRunning {
		t.Fatalf("state = %#v", state)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientDeliveryOnlySendsStartedButFallsBackToHTTPFinal(t *testing.T) {
	store := newClientTestStore(t)
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithReceiptStore(store), WithDeliveryEnabled(true), WithResultsEnabled(false))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelopeWithDirectives(hello.MessageID, wsprotocol.HelloAckPayload{DeliveryEnabled: true})
	waitFor(t, func() bool { return client.IsActive() }, "client to become active")
	receipt := localtaskstore.TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"}
	requireNoError(t, client.RecordStarted(context.Background(), receipt))
	requireNoError(t, client.SendStarted(context.Background(), receipt))
	started := conn.waitForWrite(t)
	if started.Type != wsprotocol.TypeTaskStarted {
		t.Fatalf("started type = %q", started.Type)
	}

	err := client.SendFinal(context.Background(), localtaskstore.FinalResult{TaskID: "task-1", ExecutionAttemptID: "attempt-1", Status: "completed"})
	if err == nil {
		t.Fatal("expected disabled result channel to force HTTP final fallback")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientDuplicateTaskDeliverReacksWithoutDuplicateQueue(t *testing.T) {
	telemetryPath := filepath.Join(t.TempDir(), "hostlink-ws-telemetry.jsonl")
	t.Setenv("HOSTLINK_WS_TELEMETRY_PATH", telemetryPath)
	store := newClientTestStore(t)
	requireNoError(t, store.RecordStarted("task-1", "attempt-1"))
	enqueuer := &fakeTaskEnqueuer{}
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithReceiptStore(store), WithTaskEnqueuer(enqueuer))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelope(hello.MessageID)
	conn.readCh <- deliverEnvelope("msg_deliver", "task-1", "attempt-1", "printf hi", 2)

	started := conn.waitForWrite(t)
	if started.Type != wsprotocol.TypeTaskStarted {
		t.Fatalf("started type = %q", started.Type)
	}
	if len(enqueuer.tasks()) != 0 {
		t.Fatalf("queued tasks = %#v, want none", enqueuer.tasks())
	}
	entries := telemetryEntries(t, telemetryPath)
	duplicate := findTelemetryEntry(entries, func(entry map[string]any) bool {
		return entry["event"] == "hostlink.agent_ws.task.deliver.duplicate"
	})
	duplicateMetric := findTelemetryEntry(entries, func(entry map[string]any) bool {
		return entry["metric_name"] == "hostlink.agent_ws.delivery.duplicates"
	})
	if duplicate["task_id"] != "task-1" || duplicate["execution_attempt_id"] != "attempt-1" {
		t.Fatalf("duplicate entry = %#v", duplicate)
	}
	if duplicateMetric["task_id"] != "task-1" {
		t.Fatalf("duplicate metric = %#v", duplicateMetric)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientReceivedDuplicateTaskDeliverReacksAndQueuesUnstartedAttempt(t *testing.T) {
	telemetryPath := filepath.Join(t.TempDir(), "hostlink-ws-telemetry.jsonl")
	t.Setenv("HOSTLINK_WS_TELEMETRY_PATH", telemetryPath)
	store := newClientTestStore(t)
	_, err := store.RecordReceived(localtaskstore.TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"})
	requireNoError(t, err)
	enqueuer := &fakeTaskEnqueuer{}
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithReceiptStore(store), WithTaskEnqueuer(enqueuer))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelope(hello.MessageID)
	conn.readCh <- deliverEnvelope("msg_deliver", "task-1", "attempt-1", "printf hi", 2)

	received := conn.waitForWrite(t)
	if received.Type != wsprotocol.TypeTaskReceived {
		t.Fatalf("received type = %q", received.Type)
	}
	waitFor(t, func() bool { return len(enqueuer.tasks()) == 1 }, "the unstarted attempt to be queued")
	entries := telemetryEntries(t, telemetryPath)
	duplicate := findTelemetryEntry(entries, func(entry map[string]any) bool {
		return entry["event"] == "hostlink.agent_ws.task.deliver.duplicate"
	})
	duplicateMetric := findTelemetryEntry(entries, func(entry map[string]any) bool {
		return entry["metric_name"] == "hostlink.agent_ws.delivery.duplicates"
	})
	if duplicate["state"] != localtaskstore.TaskStatusReceived {
		t.Fatalf("duplicate entry = %#v", duplicate)
	}
	if duplicateMetric["task_id"] != "task-1" {
		t.Fatalf("duplicate metric = %#v", duplicateMetric)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientFinalDuplicateTaskDeliverResendsUnackedFinalWithoutQueue(t *testing.T) {
	store := newClientTestStore(t)
	requireNoError(t, store.RecordFinal(localtaskstore.FinalResult{
		MessageID:          "msg-final-1",
		TaskID:             "task-1",
		ExecutionAttemptID: "attempt-1",
		Status:             "completed",
		ExitCode:           0,
		Payload:            `{"status":"completed","exit_code":0,"output_truncated":false,"error_truncated":false}`,
	}))
	enqueuer := &fakeTaskEnqueuer{}
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithReceiptStore(store), WithResultOutbox(store), WithTaskEnqueuer(enqueuer))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelope(hello.MessageID)
	replayed := conn.waitForWrite(t)
	if replayed.Type != wsprotocol.TypeTaskFinal {
		t.Fatalf("hello replay type = %q", replayed.Type)
	}
	conn.readCh <- deliverEnvelope("msg_deliver", "task-1", "attempt-1", "printf hi", 2)

	final := conn.waitForWrite(t)
	if final.Type != wsprotocol.TypeTaskFinal || final.MessageID != "msg-final-1" {
		t.Fatalf("final duplicate response = %#v", final)
	}
	if len(enqueuer.tasks()) != 0 {
		t.Fatalf("queued tasks = %#v, want none", enqueuer.tasks())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}
