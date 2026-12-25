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
	if result.Status != "failed" || result.ExitCode != -1 || result.Error != localtaskstore.AdoptedRunError {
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

func (f *failingFinalizer) FinalizeAbandonedRun(ctx context.Context, taskID, executionAttemptID, reason string) error {
	return errors.New("store down")
}
