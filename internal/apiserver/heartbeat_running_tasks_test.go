package apiserver

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"hostlink/domain/task"
	"hostlink/internal/slowrequest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func captureHeartbeatBody(t *testing.T, req HeartbeatRequest) string {
	t.Helper()
	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"message":"ok"}`))
	}))
	defer server.Close()

	_, err := setupTestClient(t, server.URL).Heartbeat(context.Background(), "test-agent-123", req)
	require.NoError(t, err)
	return string(body)
}

// TestHeartbeat_SendsAnEmptyRunningTasksListAsAnArray - [] is a report that
// nothing runs; it must not be dropped (selfhost #7740).
func TestHeartbeat_SendsAnEmptyRunningTasksListAsAnArray(t *testing.T) {
	body := captureHeartbeatBody(t, HeartbeatRequest{RunningTasks: []task.RunningAttempt{}})

	assert.JSONEq(t, `{"running_tasks":[]}`, body)
}

func TestHeartbeat_SendsTheRunningTasks(t *testing.T) {
	body := captureHeartbeatBody(t, HeartbeatRequest{RunningTasks: []task.RunningAttempt{
		{TaskID: "tsk_a", ExecutionAttemptID: "att_a"},
		{TaskID: "tsk_b", ExecutionAttemptID: "att_b"},
	}})

	assert.JSONEq(t, `{"running_tasks":[{"task_id":"tsk_a","execution_attempt_id":"att_a"},{"task_id":"tsk_b","execution_attempt_id":"att_b"}]}`, body)
}

func TestHeartbeat_SendsTheRunningTasksBesideTheSlowRequests(t *testing.T) {
	body := captureHeartbeatBody(t, HeartbeatRequest{
		SlowRequests: []slowrequest.Count{{Endpoint: "/api/v1/tasks", Method: "GET", Count: 1, MaxMs: 4100}},
		RunningTasks: []task.RunningAttempt{{TaskID: "tsk_a", ExecutionAttemptID: "att_a"}},
	})

	assert.JSONEq(t, `{"slow_requests":[{"endpoint":"/api/v1/tasks","method":"GET","count":1,"max_ms":4100}],"running_tasks":[{"task_id":"tsk_a","execution_attempt_id":"att_a"}]}`, body)
}

// TestHeartbeat_WithNoReportPostsNoBody - a nil list is no report, and an
// empty request still posts no body, as before.
func TestHeartbeat_WithNoReportPostsNoBody(t *testing.T) {
	body := captureHeartbeatBody(t, HeartbeatRequest{})

	assert.Empty(t, body)
}
