package taskjob

import (
	"context"
	"errors"
	"hostlink/app/services/localtaskstore"
	"hostlink/domain/task"
	"testing"
	"time"
)

// fakeAdoptedProcess is an adopted run's process: Wait returns once exited is closed.
type fakeAdoptedProcess struct {
	exited chan struct{}
}

func newFakeAdoptedProcess() *fakeAdoptedProcess {
	return &fakeAdoptedProcess{exited: make(chan struct{})}
}

func (p *fakeAdoptedProcess) wait(ctx context.Context) error {
	select {
	case <-p.exited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestAdoptListsTheRunAndSkipsARedeliveryOfItsTask(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
	process := newFakeAdoptedProcess()

	job.Adopt([]AdoptedRun{{TaskID: "tsk_live", ExecutionAttemptID: "att_live", Wait: process.wait}})
	if err := job.Enqueue(context.Background(), task.Task{ID: "tsk_live", ExecutionAttemptID: "att_new", Command: "true"}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	got := job.RunningTasks()
	if len(got) != 1 || got[0] != (task.RunningAttempt{TaskID: "tsk_live", ExecutionAttemptID: "att_live"}) {
		t.Fatalf("running tasks = %#v, want only the adopted attempt", got)
	}
}

func TestAdoptedRunWithoutAFinalizerIsReportedFailedOverHTTP(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
	process := newFakeAdoptedProcess()
	reporter := &fakeTaskReporter{}
	job.Adopt([]AdoptedRun{{TaskID: "tsk_live", ExecutionAttemptID: "att_live", Wait: process.wait}})
	cancel := job.Register(context.Background(), &fakeTaskFetcher{}, reporter)
	defer func() {
		cancel()
		job.Shutdown()
	}()

	close(process.exited)
	waitForReports(t, reporter, 1)
	waitForRunningTasks(t, job, []task.RunningAttempt{})

	result := reporter.resultsSnapshot()[0]
	if result.Status != "failed" || result.ExitCode != -1 || result.Error != localtaskstore.AdoptedRunError || result.ExecutionAttemptID != "att_live" || result.InterruptReason != "adopted_run_output_lost" {
		t.Fatalf("result = %#v", result)
	}
}

func TestAdoptedRunWhoseFinalizerFailsIsReportedOverHTTP(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
	process := newFakeAdoptedProcess()
	reporter := &fakeTaskReporter{}
	channel := &failingFinalizer{}
	job.Adopt([]AdoptedRun{{TaskID: "tsk_live", ExecutionAttemptID: "att_live", Wait: process.wait}})
	cancel := job.Register(context.Background(), &fakeTaskFetcher{}, reporter, channel)
	defer func() {
		cancel()
		job.Shutdown()
	}()

	close(process.exited)
	waitForReports(t, reporter, 1)
}

// TestAdoptedRunOnShutdownIsNotFinalized: its record stays running for the next agent process
// to adopt again.
func TestAdoptedRunOnShutdownIsNotFinalized(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
	process := newFakeAdoptedProcess()
	reporter := &fakeTaskReporter{}
	channel := &panickingResultChannel{}
	job.Adopt([]AdoptedRun{{TaskID: "tsk_live", ExecutionAttemptID: "att_live", Wait: process.wait}})
	cancel := job.Register(context.Background(), &fakeTaskFetcher{}, reporter, channel)

	cancel()
	job.Shutdown()
	time.Sleep(10 * time.Millisecond)

	if len(channel.finalizedAttempts()) != 0 || len(reporter.resultsSnapshot()) != 0 {
		t.Fatalf("finalized %#v, reported %#v; want nothing on shutdown", channel.finalizedAttempts(), reporter.resultsSnapshot())
	}
}

type failingFinalizer struct {
	fakeResultChannel
}

func (f *failingFinalizer) FinalizeAbandonedRun(ctx context.Context, taskID, executionAttemptID string, why localtaskstore.Interruption) (localtaskstore.FinalOutcome, error) {
	return localtaskstore.FinalNotQueued, errors.New("store down")
}

// TestAdoptedRunIsReportedOverHTTPUnlessTheWebSocketDeliversItsFinal: results off, or no live
// record (adopted by its markers alone), means the server would not hear of it otherwise.
func TestAdoptedRunIsReportedOverHTTPUnlessTheWebSocketDeliversItsFinal(t *testing.T) {
	for name, outcome := range map[string]localtaskstore.FinalOutcome{
		"results off":       localtaskstore.FinalQueuedLocally,
		"no live record":    localtaskstore.FinalNotQueued,
		"never a record":    localtaskstore.FinalNoRecord,
		"delivered over ws": localtaskstore.FinalQueuedForWebSocket,
	} {
		t.Run(name, func(t *testing.T) {
			job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
			process := newFakeAdoptedProcess()
			reporter := &fakeTaskReporter{}
			channel := &panickingResultChannel{outcome: outcome}
			job.Adopt([]AdoptedRun{{TaskID: "tsk_live", ExecutionAttemptID: "att_live", Wait: process.wait}})
			cancel := job.Register(context.Background(), &fakeTaskFetcher{}, reporter, channel)
			defer func() {
				cancel()
				job.Shutdown()
			}()

			close(process.exited)
			waitForRunningTasks(t, job, []task.RunningAttempt{})

			wantHTTP := outcome != localtaskstore.FinalQueuedForWebSocket
			if got := len(reporter.resultsSnapshot()); got != map[bool]int{true: 1, false: 0}[wantHTTP] {
				t.Fatalf("http reports = %d, want http: %t", got, wantHTTP)
			}
			if len(channel.finalizedAttempts()) != 1 {
				t.Fatalf("finalizer calls = %d, want 1", len(channel.finalizedAttempts()))
			}
		})
	}
}

// TestAdoptedAttemptlessRunBlocksARerunAndIsReportedOverHTTP: a poll-loop run has no attempt;
// adopting it by task keeps the poll loop from starting the same task beside it.
func TestAdoptedAttemptlessRunBlocksARerunAndIsReportedOverHTTP(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
	process := newFakeAdoptedProcess()
	reporter := &fakeTaskReporter{}
	channel := &panickingResultChannel{outcome: localtaskstore.FinalQueuedForWebSocket}
	job.Adopt([]AdoptedRun{{TaskID: "tsk_polled", Wait: process.wait}})
	fetcher := &fakeTaskFetcher{tasks: []task.Task{{ID: "tsk_polled", Command: "printf rerun", Status: "pending"}}}
	cancel := job.Register(context.Background(), fetcher, reporter, channel)
	defer func() {
		cancel()
		job.Shutdown()
	}()
	time.Sleep(20 * time.Millisecond)
	if got := len(reporter.resultsSnapshot()); got != 0 {
		t.Fatalf("reports = %d before the adopted run ended; the poll loop must not rerun it", got)
	}

	close(process.exited)
	waitForReports(t, reporter, 1)

	if len(channel.finalizedAttempts()) != 0 {
		t.Fatal("an attemptless run has no record to finalize")
	}
	if r := reporter.resultsSnapshot()[0]; r.Error != localtaskstore.AdoptedRunError {
		t.Fatalf("report = %#v", r)
	}
}
