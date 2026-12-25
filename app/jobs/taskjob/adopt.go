package taskjob

import (
	"context"
	"hostlink/app/services/localtaskstore"
	"hostlink/app/services/taskreporter"
	"hostlink/domain/task"

	"github.com/labstack/gommon/log"
)

// AdoptedRun is a run a previous agent process left running (tasks outlive an agent restart),
// matched to its local record (selfhost #7778).
type AdoptedRun struct {
	TaskID             string
	ExecutionAttemptID string
	// Wait blocks until the run's process has exited (nil) or ctx is done (its error).
	Wait func(ctx context.Context) error
}

// Adopt reserves each run, so the heartbeat and the hello list it and a redelivery of its task
// is skipped, and watches it once Register starts: when it ends, its spooled result is reported
// (selfhost #7787), or, with no exit code in its spool, the attempt is finalized as interrupted;
// then the reservation is released. Call it before Register and before anything reports.
func (tj *TaskJob) Adopt(runs []AdoptedRun) {
	for _, run := range runs {
		if !tj.acquireTask(task.Task{ID: run.TaskID, ExecutionAttemptID: run.ExecutionAttemptID}) {
			continue
		}
		tj.adoptedMu.Lock()
		tj.adopted = append(tj.adopted, run)
		tj.adoptedMu.Unlock()
	}
}

func (tj *TaskJob) watchAdoptedRuns(ctx context.Context, tr taskreporter.TaskReporter, channel ResultChannel) {
	tj.adoptedMu.Lock()
	runs := tj.adopted
	tj.adopted = nil
	tj.adoptedMu.Unlock()
	for _, run := range runs {
		tj.wg.Add(1)
		go func(run AdoptedRun) {
			defer tj.wg.Done()
			tj.watchAdoptedRun(ctx, run, tr, channel)
		}(run)
	}
}

// watchAdoptedRun waits for an adopted run to end (its process exits or its spool holds its exit
// code) and finalizes it: over the WebSocket when it delivers the final, over HTTP otherwise (no
// result channel, results off, no live record, or the finalizer failed). On shutdown it returns
// with the record still running and its spool kept, for the next agent process to adopt again.
func (tj *TaskJob) watchAdoptedRun(ctx context.Context, run AdoptedRun, tr taskreporter.TaskReporter, channel ResultChannel) {
	spool, spooled := tj.spool(run.TaskID, run.ExecutionAttemptID)
	if err := waitForAdoptedRun(ctx, run, spool, spooled); err != nil {
		return
	}
	defer tj.releaseTask(run.TaskID)
	if spooled {
		defer spool.Remove()
		if result, ok := spool.Result(); ok {
			log.Infof("adopted task %s ended with exit code %d (execution_attempt_id=%s); reporting its spooled result", run.TaskID, result.ExitCode, run.ExecutionAttemptID)
			deliverResult(ctx, run.TaskID, run.ExecutionAttemptID, spooledResult(result), tr, channel)
			return
		}
	}
	log.Infof("adopted task %s ended (execution_attempt_id=%s); reporting it interrupted", run.TaskID, run.ExecutionAttemptID)
	if finalizer, ok := channel.(AbandonedRunFinalizer); ok && run.ExecutionAttemptID != "" {
		outcome, err := callFinalizer(ctx, finalizer, run.TaskID, run.ExecutionAttemptID, localtaskstore.AdoptedRunOutputLost)
		if err == nil && outcome == localtaskstore.FinalQueuedForWebSocket {
			return
		}
		if err != nil {
			log.Errorf("failed to finalize adopted task %s (execution_attempt_id=%s): %v", run.TaskID, run.ExecutionAttemptID, err)
		}
	}
	reportInterruptedOverHTTP(tr, run.TaskID, run.ExecutionAttemptID, localtaskstore.AdoptedRunOutputLost)
}
