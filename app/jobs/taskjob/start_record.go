package taskjob

import (
	"context"
	"hostlink/app/services/localtaskstore"
	"hostlink/app/services/taskreporter"
	"hostlink/domain/task"
)

// StartRecorder is implemented by a result channel that keeps a local record of each attempt
// (the WebSocket client and its local task store). The runner records the attempt as started
// before it launches the script: an agent that stops in between leaves a running record, which
// startup recovery ends as interrupted, never a received one a redelivery would run again
// (selfhost #7814).
type StartRecorder interface {
	RecordStarted(context.Context, localtaskstore.TaskReceipt) error
}

// QueuedRunReleaser is implemented by a result channel that keeps an attempt it queued from
// being queued again (the WebSocket client). The runner calls it when a run ends. The start is
// recorded before the launch, so an attempt whose record still says received when its run ends
// never launched, and a later delivery may queue it again (selfhost #7814).
type QueuedRunReleaser interface {
	ReleaseQueuedRun(taskID, executionAttemptID string)
}

// recordStart records the attempt as started when the channel keeps local records. It reports
// whether it recorded it.
func recordStart(ctx context.Context, t task.Task, channel ResultChannel) (bool, error) {
	recorder, ok := channel.(StartRecorder)
	if !ok {
		return false, nil
	}
	err := recorder.RecordStarted(ctx, localtaskstore.TaskReceipt{TaskID: t.ID, ExecutionAttemptID: t.ExecutionAttemptID})
	return err == nil, err
}

// releaseQueuedRun is deferred by processTaskSafe, after the task ID's reservation is released.
func releaseQueuedRun(t task.Task, channel ResultChannel) {
	if releaser, ok := channel.(QueuedRunReleaser); ok && t.ExecutionAttemptID != "" {
		releaser.ReleaseQueuedRun(t.ID, t.ExecutionAttemptID)
	}
}

// endUnlaunchedRun reports a script that failed to start. When the channel accepted the start
// (it recorded it, or it keeps no record because local delivery is off), the failed final goes
// through the channel, so a record does not stay running (a redelivery replays the final);
// otherwise, or if the channel fails, it goes over HTTP.
func (tj *TaskJob) endUnlaunchedRun(ctx context.Context, t task.Task, recorded bool, errMsg string, tr taskreporter.TaskReporter, channel ResultChannel) {
	if !recorded {
		tj.reportHTTPResult(t, tr, "failed", "", errMsg, 1)
		return
	}
	deliverResult(ctx, t.ID, t.ExecutionAttemptID, taskreporter.TaskResult{Status: "failed", Error: errMsg, ExitCode: 1}, tr, channel)
}
