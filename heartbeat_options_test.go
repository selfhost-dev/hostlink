package main

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"hostlink/app/services/heartbeat"
	"hostlink/app/services/localtaskstore"
	"hostlink/domain/task"
	"hostlink/internal/apiserver"
)

// TestHeartbeatOptionsReportUnackedFinalsOnlyWhenTheWebSocketClientStarted: only the WebSocket
// client delivers the outbox's finals, so without it they must not be renewed (selfhost #7740).
func TestHeartbeatOptionsReportUnackedFinalsOnlyWhenTheWebSocketClientStarted(t *testing.T) {
	store, err := localtaskstore.New(localtaskstore.Config{
		Path:                 filepath.Join(t.TempDir(), "task_store.db"),
		SpoolCapBytes:        1024 * 1024,
		TerminalReserveBytes: 1024,
	})
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.RecordFinal(localtaskstore.FinalResult{
		MessageID: "msg-final-1", TaskID: "tsk_done", ExecutionAttemptID: "att_done",
		Status: "completed", Payload: `{"status":"completed","exit_code":0}`,
	}); err != nil {
		t.Fatalf("record final: %v", err)
	}
	runner := fixedRunningTasks{{TaskID: "tsk_run", ExecutionAttemptID: "att_run"}}

	cases := []struct {
		name    string
		store   *localtaskstore.Store
		started bool
		want    []task.RunningAttempt
	}{
		{"client started", store, true, []task.RunningAttempt{
			{TaskID: "tsk_done", ExecutionAttemptID: "att_done"},
			{TaskID: "tsk_run", ExecutionAttemptID: "att_run"},
		}},
		{"client not started", store, false, []task.RunningAttempt{{TaskID: "tsk_run", ExecutionAttemptID: "att_run"}}},
		{"no store", nil, true, []task.RunningAttempt{{TaskID: "tsk_run", ExecutionAttemptID: "att_run"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := &recordingHeartbeatAPI{}
			svc := heartbeat.NewWithDependencies(api, fixedAgentState("agt_test"), heartbeatOptions(runner, tc.store, tc.started, nil)...)

			if _, err := svc.Send(); err != nil {
				t.Fatalf("send: %v", err)
			}

			if !reflect.DeepEqual(api.last.RunningTasks, tc.want) {
				t.Fatalf("running_tasks = %#v, want %#v", api.last.RunningTasks, tc.want)
			}
		})
	}
}

type fixedRunningTasks []task.RunningAttempt

func (f fixedRunningTasks) RunningTasks() []task.RunningAttempt {
	return append([]task.RunningAttempt{}, f...)
}

type recordingHeartbeatAPI struct {
	last apiserver.HeartbeatRequest
}

func (r *recordingHeartbeatAPI) Heartbeat(ctx context.Context, agentID string, req apiserver.HeartbeatRequest) (*apiserver.HeartbeatResponse, error) {
	r.last = req
	return &apiserver.HeartbeatResponse{}, nil
}

type fixedAgentState string

func (f fixedAgentState) Save() error                { return nil }
func (f fixedAgentState) Load() error                { return nil }
func (f fixedAgentState) GetAgentID() string         { return string(f) }
func (f fixedAgentState) SetAgentID(id string) error { return nil }
func (f fixedAgentState) Clear() error               { return nil }
