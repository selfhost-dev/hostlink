package wsprotocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHelloPayloadSendsAnEmptyRunningTasksListAsAnArray(t *testing.T) {
	payload := HelloPayload{
		ClientVersion: "1.0.0",
		Capabilities:  HelloCapabilities{DeliveryEnabled: true, CompleteTaskSnapshot: true},
		RunningTasks:  []RunningTaskAttempt{},
	}
	if err := payload.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}

	decoded := marshalToMap(t, payload)

	list, ok := decoded["running_tasks"].([]any)
	if !ok || len(list) != 0 {
		t.Fatalf("running_tasks = %#v, want []", decoded["running_tasks"])
	}
	capabilities := decoded["capabilities"].(map[string]any)
	if capabilities["complete_task_snapshot"] != true {
		t.Fatalf("capabilities = %#v", capabilities)
	}
}

func TestHelloPayloadNamesEachRunningAttempt(t *testing.T) {
	payload := HelloPayload{
		ClientVersion: "1.0.0",
		RunningTasks: []RunningTaskAttempt{
			{TaskID: "tsk_a", ExecutionAttemptID: "att_a"},
			{TaskID: "tsk_b", ExecutionAttemptID: "att_b"},
		},
	}

	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	if !strings.Contains(string(data), `"running_tasks":[{"task_id":"tsk_a","execution_attempt_id":"att_a"},{"task_id":"tsk_b","execution_attempt_id":"att_b"}]`) {
		t.Fatalf("hello = %s", data)
	}
}

func TestHelloPayloadOmitsRunningTasksAndTheCapabilityWhenUnset(t *testing.T) {
	decoded := marshalToMap(t, HelloPayload{ClientVersion: "1.0.0"})

	if _, ok := decoded["running_tasks"]; ok {
		t.Fatalf("running_tasks present: %#v", decoded["running_tasks"])
	}
	capabilities := decoded["capabilities"].(map[string]any)
	if _, ok := capabilities["complete_task_snapshot"]; ok {
		t.Fatalf("complete_task_snapshot present: %#v", capabilities)
	}
}

func TestHelloPayloadValidateRefusesARunningTaskWithoutAnAttempt(t *testing.T) {
	payload := HelloPayload{
		ClientVersion: "1.0.0",
		RunningTasks:  []RunningTaskAttempt{{TaskID: "tsk_a"}},
	}

	if err := payload.Validate(); err == nil {
		t.Fatal("validate accepted a running task without an execution_attempt_id")
	}
}

func TestHelloPayloadValidateRefusesACompleteSnapshotWithoutAList(t *testing.T) {
	payload := HelloPayload{
		ClientVersion: "1.0.0",
		Capabilities:  HelloCapabilities{CompleteTaskSnapshot: true},
	}

	if err := payload.Validate(); err == nil {
		t.Fatal("validate accepted complete_task_snapshot without running_tasks")
	}
}

// TestHelloPayloadDecodesFromAnOlderAgent: a hello without the new fields still decodes.
func TestHelloPayloadDecodesFromAnOlderAgent(t *testing.T) {
	var payload HelloPayload
	err := json.Unmarshal([]byte(`{"client_version":"0.9.0","running_task":null,"capabilities":{"results_enabled":true,"delivery_enabled":true,"sealed_env":true}}`), &payload)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if payload.RunningTasks != nil || payload.Capabilities.CompleteTaskSnapshot {
		t.Fatalf("payload = %#v", payload)
	}
	if err := payload.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

func marshalToMap(t *testing.T, value any) map[string]any {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return decoded
}

func TestUnackedFinalSnapshotSendsTheInterruptReasonOnlyWhenSet(t *testing.T) {
	with := marshalToMap(t, UnackedFinalSnapshot{MessageID: "m", TaskID: "t", ExecutionAttemptID: "a", Status: FinalStatusInterrupted, InterruptReason: "agent_panic"})
	without := marshalToMap(t, UnackedFinalSnapshot{MessageID: "m", TaskID: "t", ExecutionAttemptID: "a", Status: FinalStatusCompleted})

	if with["interrupt_reason"] != "agent_panic" {
		t.Fatalf("with = %#v", with)
	}
	if _, ok := without["interrupt_reason"]; ok {
		t.Fatalf("without = %#v", without)
	}
}
