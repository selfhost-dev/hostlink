package taskjob

import (
	"context"
	"hostlink/app/services/localtaskstore"
	"hostlink/domain/task"
	"hostlink/internal/telemetry"
	"sort"

	"github.com/labstack/gommon/log"
)

// AbandonedRunFinalizer is implemented by a result channel that keeps a local record of each
// attempt (the WebSocket client and its local task store). The runner calls it when a run
// stopped without a result, so the record does not stay "running" (selfhost #7740).
type AbandonedRunFinalizer interface {
	FinalizeAbandonedRun(ctx context.Context, taskID, executionAttemptID, reason string) error
}

// RunningTasks lists every attempt the runner holds, queued or running, ordered by task ID. It
// covers every source: the HTTP poll loop, which runs its tasks inline, and Enqueue (WebSocket
// push and heartbeat responses). An attempt reserved without an execution attempt ID is listed
// with an empty one. The heartbeat and the WebSocket hello report this list (selfhost #7740).
func (tj *TaskJob) RunningTasks() []task.RunningAttempt {
	tj.inFlightMu.Lock()
	attempts := make([]task.RunningAttempt, 0, len(tj.inFlight))
	for taskID, attemptID := range tj.inFlight {
		attempts = append(attempts, task.RunningAttempt{TaskID: taskID, ExecutionAttemptID: attemptID})
	}
	tj.inFlightMu.Unlock()
	sort.Slice(attempts, func(i, j int) bool { return attempts[i].TaskID < attempts[j].TaskID })
	return attempts
}

// recoverPanickedRun is deferred by processTaskSafe: it recovers a panic in the run and ends the
// attempt's local record.
func (tj *TaskJob) recoverPanickedRun(ctx context.Context, t task.Task, channel ResultChannel) {
	r := recover()
	if r == nil {
		return
	}
	log.Errorf("Panic recovered in processTask: %v", r)
	telemetry.Metric("hostlink.task_runner.panic", 1, map[string]any{
		"task_id": t.ID,
	})
	tj.finalizeAbandonedRun(ctx, t, channel)
}

// finalizeAbandonedRun asks the result channel to end the local record of a run the runner
// recovered from a panic. A run without an attempt ID has no local record.
func (tj *TaskJob) finalizeAbandonedRun(ctx context.Context, t task.Task, channel ResultChannel) {
	if channel == nil || t.ExecutionAttemptID == "" {
		return
	}
	finalizer, ok := channel.(AbandonedRunFinalizer)
	if !ok {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Errorf("panic while finalizing task %s after a panic (execution_attempt_id=%s): %v", t.ID, t.ExecutionAttemptID, r)
		}
	}()
	if err := finalizer.FinalizeAbandonedRun(ctx, t.ID, t.ExecutionAttemptID, localtaskstore.AbandonedRunError); err != nil {
		log.Errorf("failed to finalize task %s after a panic (execution_attempt_id=%s): %v", t.ID, t.ExecutionAttemptID, err)
	}
}
