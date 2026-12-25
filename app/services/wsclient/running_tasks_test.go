package wsclient

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"hostlink/app/services/localtaskstore"
	"hostlink/domain/task"
	"hostlink/internal/wsprotocol"
)

func TestClientHelloIsACompleteTaskSnapshotListingEveryRunningAttempt(t *testing.T) {
	store := newClientTestStore(t)
	requireNoError(t, store.RecordStarted("tsk_pushed", "att_pushed"))
	runner := &fakeRunningTasks{attempts: []task.RunningAttempt{
		{TaskID: "tsk_polled", ExecutionAttemptID: "att_polled"},
		{TaskID: "tsk_pushed", ExecutionAttemptID: "att_pushed"},
	}}
	conn := newFakeConn()
	client := newTestClient(t, &fakeDialer{conn: conn}, WithReceiptStore(store), WithRunningTasks(runner))

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	capabilities := hello.Payload["capabilities"].(map[string]any)
	if capabilities["complete_task_snapshot"] != true || capabilities["delivery_enabled"] != true {
		t.Fatalf("capabilities = %#v", capabilities)
	}
	want := []any{
		map[string]any{"task_id": "tsk_polled", "execution_attempt_id": "att_polled"},
		map[string]any{"task_id": "tsk_pushed", "execution_attempt_id": "att_pushed"},
	}
	if !reflect.DeepEqual(hello.Payload["running_tasks"], want) {
		t.Fatalf("running_tasks = %#v, want %#v", hello.Payload["running_tasks"], want)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientHelloWithNothingRunningSendsAnEmptyListAsACompleteSnapshot(t *testing.T) {
	client := newTestClient(t, &fakeDialer{}, WithReceiptStore(newClientTestStore(t)), WithRunningTasks(&fakeRunningTasks{}))

	payload := client.buildHelloPayload()

	if !payload.Capabilities.CompleteTaskSnapshot {
		t.Fatal("complete_task_snapshot not set")
	}
	if payload.RunningTasks == nil || len(payload.RunningTasks) != 0 {
		t.Fatalf("running_tasks = %#v, want []", payload.RunningTasks)
	}
	if err := payload.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if list, ok := payloadFromValue(payload)["running_tasks"].([]any); !ok || len(list) != 0 {
		t.Fatalf("wire running_tasks = %#v, want []", payloadFromValue(payload)["running_tasks"])
	}
}

// TestClientHelloAfterAFailedStoreReadIsNotACompleteSnapshot: the server would otherwise
// release every running task of the agent (selfhost #7740).
func TestClientHelloAfterAFailedStoreReadIsNotACompleteSnapshot(t *testing.T) {
	runner := &fakeRunningTasks{attempts: []task.RunningAttempt{{TaskID: "tsk_a", ExecutionAttemptID: "att_a"}}}
	client := newTestClient(t, &fakeDialer{}, WithReceiptStore(failingSnapshotStore{}), WithRunningTasks(runner))

	payload := client.buildHelloPayload()

	if payload.Capabilities.CompleteTaskSnapshot {
		t.Fatal("complete_task_snapshot set after a failed store read")
	}
	if _, ok := payloadFromValue(payload)["capabilities"].(map[string]any)["complete_task_snapshot"]; ok {
		t.Fatal("complete_task_snapshot present on the wire after a failed store read")
	}
	if !payload.Capabilities.DeliveryEnabled {
		t.Fatal("delivery_enabled changed")
	}
	if len(payload.RunningTasks) != 1 {
		t.Fatalf("running_tasks = %#v, want the runner's attempt still named", payload.RunningTasks)
	}
}

func TestClientHelloWithoutAStoreIsNotACompleteSnapshot(t *testing.T) {
	client := newTestClient(t, &fakeDialer{}, WithRunningTasks(&fakeRunningTasks{}))

	if client.buildHelloPayload().Capabilities.CompleteTaskSnapshot {
		t.Fatal("complete_task_snapshot set without a store")
	}
}

func TestClientHelloWithoutATaskRunnerOmitsTheListAndTheCapability(t *testing.T) {
	client := newTestClient(t, &fakeDialer{}, WithReceiptStore(newClientTestStore(t)))

	wire := payloadFromValue(client.buildHelloPayload())

	if _, ok := wire["running_tasks"]; ok {
		t.Fatalf("running_tasks present: %#v", wire["running_tasks"])
	}
	if _, ok := wire["capabilities"].(map[string]any)["complete_task_snapshot"]; ok {
		t.Fatal("complete_task_snapshot present without a task runner")
	}
}

// TestClientHelloWithAnAttemptlessRunIsNotACompleteSnapshot: an attempt without an ID cannot be
// named, so the list may miss a task the server holds for this agent.
func TestClientHelloWithAnAttemptlessRunIsNotACompleteSnapshot(t *testing.T) {
	runner := &fakeRunningTasks{attempts: []task.RunningAttempt{
		{TaskID: "tsk_a", ExecutionAttemptID: "att_a"},
		{TaskID: "tsk_polled"},
	}}
	client := newTestClient(t, &fakeDialer{}, WithReceiptStore(newClientTestStore(t)), WithRunningTasks(runner))

	payload := client.buildHelloPayload()

	if payload.Capabilities.CompleteTaskSnapshot {
		t.Fatal("complete_task_snapshot set with an attemptless run")
	}
	want := []wsprotocol.RunningTaskAttempt{{TaskID: "tsk_a", ExecutionAttemptID: "att_a"}}
	if !reflect.DeepEqual(payload.RunningTasks, want) {
		t.Fatalf("running_tasks = %#v, want %#v", payload.RunningTasks, want)
	}
	if err := payload.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

func TestClientFinalizeAbandonedRunSendsTheInterruptedFinalAndEndsTheRecord(t *testing.T) {
	store := newClientTestStore(t)
	conn := newFakeConn()
	client := newTestClient(t, &fakeDialer{conn: conn}, WithReceiptStore(store), WithResultOutbox(store), WithRecoveryStore(store))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()
	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelope(hello.MessageID)
	waitFor(t, func() bool { return client.IsActive() }, "client to become active")
	requireNoError(t, client.SendStarted(context.Background(), localtaskstore.TaskReceipt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"}))
	conn.waitForWrite(t)

	outcome, err := client.FinalizeAbandonedRun(context.Background(), "task-1", "attempt-1", localtaskstore.AgentPanic)
	requireNoError(t, err)
	if outcome != localtaskstore.FinalQueuedForWebSocket {
		t.Fatalf("outcome = %v", outcome)
	}

	final := conn.waitForWrite(t)
	if final.Type != wsprotocol.TypeTaskFinal || final.TaskID != "task-1" || final.ExecutionAttemptID != "attempt-1" {
		t.Fatalf("final = %#v", final)
	}
	if final.Payload["status"] != "interrupted" || final.Payload["error"] != localtaskstore.AbandonedRunError || final.Payload["interrupt_reason"] != "agent_panic" {
		t.Fatalf("final payload = %#v", final.Payload)
	}
	next := client.buildHelloPayload()
	if next.RunningTask != nil {
		t.Fatalf("next hello still names the run: %#v", next.RunningTask)
	}
	if len(next.UnackedFinals) != 1 || next.UnackedFinals[0].Status != wsprotocol.FinalStatusInterrupted || next.UnackedFinals[0].InterruptReason != "agent_panic" {
		t.Fatalf("next hello unacked finals = %#v", next.UnackedFinals)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientFinalizeAbandonedRunWithResultsOffEndsTheRecordWithoutSending(t *testing.T) {
	store := newClientTestStore(t)
	requireNoError(t, store.RecordStarted("task-1", "attempt-1"))
	client := newTestClient(t, &fakeDialer{}, WithReceiptStore(store), WithResultOutbox(store), WithRecoveryStore(store), WithResultsEnabled(false))

	outcome, err := client.FinalizeAbandonedRun(context.Background(), "task-1", "attempt-1", localtaskstore.AgentPanic)
	requireNoError(t, err)
	if outcome != localtaskstore.FinalQueuedLocally {
		t.Fatalf("outcome = %v, want FinalQueuedLocally so the runner reports over HTTP", outcome)
	}

	state, err := store.TaskState("task-1", "attempt-1")
	requireNoError(t, err)
	if state.Status != localtaskstore.TaskStatusInterrupted {
		t.Fatalf("state = %#v", state)
	}
}

func TestClientFinalizeAbandonedRunWithoutARecoveryStoreDoesNothing(t *testing.T) {
	client := newTestClient(t, &fakeDialer{})

	if outcome, err := client.FinalizeAbandonedRun(context.Background(), "task-1", "attempt-1", localtaskstore.AgentPanic); err != nil || outcome != localtaskstore.FinalNoRecord {
		t.Fatalf("FinalizeAbandonedRun without a recovery store: %v, %v", outcome, err)
	}
}

// TestClientHelloNamesARunThatEndsWhileTheStoreIsRead: a run the runner held before the store
// read is named even if it has let go by the second ask (its final was written after the
// snapshot).
func TestClientHelloNamesARunThatEndsWhileTheStoreIsRead(t *testing.T) {
	runner := &endingRunningTasks{answers: [][]task.RunningAttempt{
		{{TaskID: "tsk_a", ExecutionAttemptID: "att_a"}, {TaskID: "tsk_b", ExecutionAttemptID: "att_b"}},
		{{TaskID: "tsk_b", ExecutionAttemptID: "att_b"}, {TaskID: "tsk_c", ExecutionAttemptID: "att_c"}},
	}}
	client := newTestClient(t, &fakeDialer{}, WithReceiptStore(newClientTestStore(t)), WithRunningTasks(runner))

	payload := client.buildHelloPayload()

	want := []wsprotocol.RunningTaskAttempt{
		{TaskID: "tsk_a", ExecutionAttemptID: "att_a"},
		{TaskID: "tsk_b", ExecutionAttemptID: "att_b"},
		{TaskID: "tsk_c", ExecutionAttemptID: "att_c"},
	}
	if !reflect.DeepEqual(payload.RunningTasks, want) {
		t.Fatalf("running_tasks = %#v, want %#v", payload.RunningTasks, want)
	}
	if !payload.Capabilities.CompleteTaskSnapshot {
		t.Fatal("complete_task_snapshot not set")
	}
}

// TestClientHelloOverTheReportCapIsNotACompleteSnapshot: heartbeats send no report over the
// cap, so a released task could never be taken back.
func TestClientHelloOverTheReportCapIsNotACompleteSnapshot(t *testing.T) {
	attempts := make([]task.RunningAttempt, 0, task.MaxReportedAttempts+1)
	for i := 0; i <= task.MaxReportedAttempts; i++ {
		attempts = append(attempts, task.RunningAttempt{TaskID: fmt.Sprintf("tsk_%02d", i), ExecutionAttemptID: fmt.Sprintf("att_%02d", i)})
	}
	client := newTestClient(t, &fakeDialer{}, WithReceiptStore(newClientTestStore(t)), WithRunningTasks(&fakeRunningTasks{attempts: attempts}))

	payload := client.buildHelloPayload()

	if payload.Capabilities.CompleteTaskSnapshot {
		t.Fatal("complete_task_snapshot set over the report cap")
	}
	if len(payload.RunningTasks) != task.MaxReportedAttempts+1 {
		t.Fatalf("running_tasks len = %d, want every attempt named", len(payload.RunningTasks))
	}
}

// endingRunningTasks answers each RunningTasks call with the next list.
type endingRunningTasks struct {
	mu      sync.Mutex
	answers [][]task.RunningAttempt
}

func (e *endingRunningTasks) RunningTasks() []task.RunningAttempt {
	e.mu.Lock()
	defer e.mu.Unlock()
	answer := e.answers[0]
	if len(e.answers) > 1 {
		e.answers = e.answers[1:]
	}
	return answer
}

func WithRunningTasks(lister RunningTaskLister) clientOption {
	return func(cfg *Config) { cfg.RunningTasks = lister }
}

func WithRecoveryStore(store localtaskstore.RecoveryStore) clientOption {
	return func(cfg *Config) { cfg.RecoveryStore = store }
}

type fakeRunningTasks struct {
	mu       sync.Mutex
	attempts []task.RunningAttempt
}

func (f *fakeRunningTasks) RunningTasks() []task.RunningAttempt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]task.RunningAttempt{}, f.attempts...)
}

// failingSnapshotStore is a receipt store whose snapshot read fails.
type failingSnapshotStore struct{}

func (failingSnapshotStore) RecordReceived(localtaskstore.TaskReceipt) (localtaskstore.TaskState, error) {
	return localtaskstore.TaskState{}, nil
}
func (failingSnapshotStore) RecordStarted(string, string) error         { return nil }
func (failingSnapshotStore) StartReceived(string, string) (bool, error) { return false, nil }
func (failingSnapshotStore) TaskState(string, string) (localtaskstore.TaskState, error) {
	return localtaskstore.TaskState{}, nil
}
func (failingSnapshotStore) DiscardReceived(string, string) error { return nil }
func (failingSnapshotStore) Snapshot() (localtaskstore.Snapshot, error) {
	return localtaskstore.Snapshot{}, errors.New("database is locked")
}

// TestClientHelloNamesBothAttemptsOfATaskTakenUpAgainWhileTheStoreIsRead: the server matches the
// hello on (task, attempt) pairs, so both answers are named.
func TestClientHelloNamesBothAttemptsOfATaskTakenUpAgainWhileTheStoreIsRead(t *testing.T) {
	runner := &endingRunningTasks{answers: [][]task.RunningAttempt{
		{{TaskID: "tsk_b", ExecutionAttemptID: "att_b1"}},
		{{TaskID: "tsk_b", ExecutionAttemptID: "att_b2"}},
	}}
	client := newTestClient(t, &fakeDialer{}, WithReceiptStore(newClientTestStore(t)), WithRunningTasks(runner))

	payload := client.buildHelloPayload()

	want := []wsprotocol.RunningTaskAttempt{
		{TaskID: "tsk_b", ExecutionAttemptID: "att_b1"},
		{TaskID: "tsk_b", ExecutionAttemptID: "att_b2"},
	}
	if !reflect.DeepEqual(payload.RunningTasks, want) {
		t.Fatalf("running_tasks = %#v, want %#v", payload.RunningTasks, want)
	}
}

// TestClientHelloCountsUnacknowledgedFinalsTowardsTheReportCap: the heartbeat reports them
// beside the runner's attempts, so the hello's cap check counts them too.
func TestClientHelloCountsUnacknowledgedFinalsTowardsTheReportCap(t *testing.T) {
	store := newClientTestStore(t)
	for i := 0; i < 4; i++ {
		requireNoError(t, store.RecordFinal(localtaskstore.FinalResult{
			MessageID: fmt.Sprintf("msg-final-%d", i), TaskID: fmt.Sprintf("tsk_done_%d", i), ExecutionAttemptID: fmt.Sprintf("att_done_%d", i),
			Status: "completed", Payload: `{"status":"completed","exit_code":0}`,
		}))
	}
	attempts := make([]task.RunningAttempt, 0, 30)
	for i := 0; i < 30; i++ {
		attempts = append(attempts, task.RunningAttempt{TaskID: fmt.Sprintf("tsk_%02d", i), ExecutionAttemptID: fmt.Sprintf("att_%02d", i)})
	}
	client := newTestClient(t, &fakeDialer{}, WithReceiptStore(store), WithRunningTasks(&fakeRunningTasks{attempts: attempts}))

	payload := client.buildHelloPayload()

	if payload.Capabilities.CompleteTaskSnapshot {
		t.Fatal("complete_task_snapshot set with 30 running and 4 unacknowledged finals (34 > 33)")
	}
}

// TestClientHelloIsNotACompleteSnapshotWhileTheRecoveryGateSaysSo: a leftover run of the
// previous agent process may be alive and unlisted (selfhost #7778).
func TestClientHelloIsNotACompleteSnapshotWhileTheRecoveryGateSaysSo(t *testing.T) {
	reason := "leftover_task_alive"
	gate := func() string { return reason }
	client := newTestClient(t, &fakeDialer{}, WithReceiptStore(newClientTestStore(t)), WithRunningTasks(&fakeRunningTasks{}), func(cfg *Config) { cfg.TaskSnapshotGate = gate })

	if client.buildHelloPayload().Capabilities.CompleteTaskSnapshot {
		t.Fatal("complete_task_snapshot set while the recovery gate withholds it")
	}

	reason = ""
	if !client.buildHelloPayload().Capabilities.CompleteTaskSnapshot {
		t.Fatal("complete_task_snapshot not set once the recovery gate allows it")
	}
}

// TestClientFinalizeAbandonedRunTellsANeverRecordedAttemptFromAnEndedOne: local delivery off
// records nothing, so that result still needs reporting; an ended record does not (R4-3).
func TestClientFinalizeAbandonedRunTellsANeverRecordedAttemptFromAnEndedOne(t *testing.T) {
	store := newClientTestStore(t)
	requireNoError(t, store.RecordFinal(localtaskstore.FinalResult{
		MessageID: "msg-final", TaskID: "task-ended", ExecutionAttemptID: "attempt-ended", Status: "completed", Payload: `{"status":"completed"}`,
	}))
	client := newTestClient(t, &fakeDialer{}, WithReceiptStore(store), WithResultOutbox(store), WithRecoveryStore(store))

	never, err := client.FinalizeAbandonedRun(context.Background(), "task-none", "attempt-none", localtaskstore.AgentPanic)
	requireNoError(t, err)
	ended, err := client.FinalizeAbandonedRun(context.Background(), "task-ended", "attempt-ended", localtaskstore.AgentPanic)
	requireNoError(t, err)

	if never != localtaskstore.FinalNoRecord || ended != localtaskstore.FinalNotQueued {
		t.Fatalf("outcomes = %v, %v; want FinalNoRecord, FinalNotQueued", never, ended)
	}
}

// TestClientHelloUnackedFinalCarriesTheInterruptReasonOnTheWire: a final queued while the session
// was down reaches the server through the hello (R5-1).
func TestClientHelloUnackedFinalCarriesTheInterruptReasonOnTheWire(t *testing.T) {
	store := newClientTestStore(t)
	requireNoError(t, store.RecordStarted("task-1", "attempt-1"))
	_, _, err := store.MarkAttemptInterrupted("task-1", "attempt-1", localtaskstore.AdoptedRunOutputLost)
	requireNoError(t, err)
	client := newTestClient(t, &fakeDialer{}, WithReceiptStore(store), WithResultOutbox(store), WithRecoveryStore(store))

	finals := payloadFromValue(client.buildHelloPayload())["unacked_finals"].([]any)

	if len(finals) != 1 || finals[0].(map[string]any)["interrupt_reason"] != "adopted_run_output_lost" {
		t.Fatalf("unacked_finals = %#v", finals)
	}
}
