package taskreporter

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestTaskReporter_SendsTheAttemptAndInterruptReasonOnlyWhenSet - an agent-synthesized
// interrupted result names its attempt and structured reason (selfhost #7760, #7778); an
// ordinary result's body is unchanged.
func TestTaskReporter_SendsTheAttemptAndInterruptReasonOnlyWhenSet(t *testing.T) {
	keys := setupTestKeys(t)
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		bodies = append(bodies, body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	reporter := setupTestReporter(t, server.URL, keys)

	if err := reporter.Report("task-1", &TaskResult{Status: "failed", Error: "lost", ExitCode: -1, ExecutionAttemptID: "att-1", InterruptReason: "adopted_run_output_lost"}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Report("task-2", &TaskResult{Status: "completed"}); err != nil {
		t.Fatal(err)
	}

	if bodies[0]["execution_attempt_id"] != "att-1" || bodies[0]["interrupt_reason"] != "adopted_run_output_lost" || bodies[0]["error"] != "lost" {
		t.Fatalf("interrupted body = %#v", bodies[0])
	}
	if _, ok := bodies[1]["interrupt_reason"]; ok {
		t.Fatalf("ordinary body carries interrupt_reason: %#v", bodies[1])
	}
	if _, ok := bodies[1]["execution_attempt_id"]; ok {
		t.Fatalf("ordinary body carries execution_attempt_id: %#v", bodies[1])
	}
}
