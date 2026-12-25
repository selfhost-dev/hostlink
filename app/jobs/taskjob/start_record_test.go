package taskjob

import (
	"context"
	"errors"
	"fmt"
	"hostlink/app/services/localtaskstore"
	"hostlink/domain/task"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordingResultChannel keeps the order of the calls the runner makes, and what it records as
// started and releases, like the WebSocket client.
type recordingResultChannel struct {
	fakeResultChannel
	recordErr error
	// recordedFile, when set, is written once the start is recorded, after a pause that gives a
	// script launched too early time to see it missing.
	recordedFile string
	callsMu      sync.Mutex
	calls        []string
	released     []task.RunningAttempt
}

func (r *recordingResultChannel) RecordStarted(ctx context.Context, receipt localtaskstore.TaskReceipt) error {
	r.log("record_started")
	if r.recordedFile == "" {
		return r.recordErr
	}
	time.Sleep(100 * time.Millisecond)
	if r.recordErr != nil {
		return r.recordErr
	}
	return os.WriteFile(r.recordedFile, nil, 0o600)
}

func (r *recordingResultChannel) SendStarted(ctx context.Context, receipt localtaskstore.TaskReceipt) error {
	r.log("send_started")
	return r.fakeResultChannel.SendStarted(ctx, receipt)
}

func (r *recordingResultChannel) SendFinal(ctx context.Context, result localtaskstore.FinalResult) error {
	r.log("send_final")
	return r.fakeResultChannel.SendFinal(ctx, result)
}

func (r *recordingResultChannel) ReleaseQueuedRun(taskID, executionAttemptID string) {
	r.callsMu.Lock()
	defer r.callsMu.Unlock()
	r.calls = append(r.calls, "release")
	r.released = append(r.released, task.RunningAttempt{TaskID: taskID, ExecutionAttemptID: executionAttemptID})
}

func (r *recordingResultChannel) log(call string) {
	r.callsMu.Lock()
	defer r.callsMu.Unlock()
	r.calls = append(r.calls, call)
}

func (r *recordingResultChannel) callLog() string {
	r.callsMu.Lock()
	defer r.callsMu.Unlock()
	return strings.Join(r.calls, ",")
}

func TestTaskJobRecordsTheStartBeforeItLaunchesTheScript(t *testing.T) {
	dir := t.TempDir()
	recorded := filepath.Join(dir, "recorded")
	early := filepath.Join(dir, "launched_before_record")
	channel := &recordingResultChannel{recordedFile: recorded}
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})

	job.processTaskSafe(context.Background(), task.Task{ID: "task-1", ExecutionAttemptID: "attempt-1", Command: "test -e " + recorded + " || touch " + early}, &fakeTaskReporter{}, channel)

	if _, err := os.Stat(early); err == nil {
		t.Fatal("the script launched before its start was recorded")
	}
	if got := channel.callLog(); got != "record_started,send_started,send_final,release" {
		t.Fatalf("calls = %s", got)
	}
}

// TestTaskJobDoesNotLaunchAScriptWhoseStartIsNotRecorded: an agent that stopped after the
// launch would otherwise leave a received record, and a redelivery would run the script again
// (selfhost #7814).
func TestTaskJobDoesNotLaunchAScriptWhoseStartIsNotRecorded(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	channel := &recordingResultChannel{recordErr: errors.New("store down"), recordedFile: filepath.Join(t.TempDir(), "recorded")}
	reporter := &fakeTaskReporter{}
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})

	job.processTaskSafe(context.Background(), task.Task{ID: "task-1", ExecutionAttemptID: "attempt-1", Command: "touch " + marker}, reporter, channel)

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the script ran without its start recorded")
	}
	if got := channel.callLog(); got != "record_started,release" {
		t.Fatalf("calls = %s", got)
	}
	if len(reporter.results) != 1 || reporter.results[0].Status != "failed" || !strings.Contains(reporter.results[0].Error, "store down") {
		t.Fatalf("http reports = %#v", reporter.results)
	}
}

// TestTaskJobSkipsAnAttemptDiscardedBeforeItsStart: the server discarded the attempt while it
// waited in the queue and has moved on, so the script is not launched and nothing is reported
// (selfhost #7814).
func TestTaskJobSkipsAnAttemptDiscardedBeforeItsStart(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	channel := &recordingResultChannel{recordErr: fmt.Errorf("task-1: %w", localtaskstore.ErrStaleAttempt)}
	reporter := &fakeTaskReporter{}
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})

	job.processTaskSafe(context.Background(), task.Task{ID: "task-1", ExecutionAttemptID: "attempt-1", Command: "touch " + marker}, reporter, channel)

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the script of a discarded attempt ran")
	}
	if got := channel.callLog(); got != "record_started,release" {
		t.Fatalf("calls = %s", got)
	}
	if len(reporter.results) != 0 {
		t.Fatalf("http reports = %#v, want none for a discarded attempt", reporter.results)
	}
}

// TestTaskJobEndsTheRecordOfAScriptThatFailsToStart: its record says running, so it gets the
// failed final; a redelivery replays it rather than running the task.
func TestTaskJobEndsTheRecordOfAScriptThatFailsToStart(t *testing.T) {
	channel := &recordingResultChannel{}
	reporter := &fakeTaskReporter{}
	job := NewJobWithConf(TaskJobConfig{
		Trigger:         runOnceTrigger,
		SealedEnvOpener: func(string, string) (map[string]string, error) { return map[string]string{"BAD": "a\x00b"}, nil },
	})

	job.processTaskSafe(context.Background(), task.Task{ID: "task-1", ExecutionAttemptID: "attempt-1", Command: "true", SealedEnv: "envelope"}, reporter, channel)

	if got := channel.callLog(); got != "record_started,send_final,release" {
		t.Fatalf("calls = %s", got)
	}
	final := channel.finals[0]
	if final.TaskID != "task-1" || final.ExecutionAttemptID != "attempt-1" || final.Status != "failed" || final.ExitCode != 1 {
		t.Fatalf("final = %#v", final)
	}
	if len(reporter.results) != 0 {
		t.Fatalf("http reports = %#v, want none when the final is recorded", reporter.results)
	}
}

// TestTaskJobReleasesARunThatFailedBeforeItsStartWasRecorded: the record still says received,
// so a later delivery may queue the attempt again (selfhost #7814).
func TestTaskJobReleasesARunThatFailedBeforeItsStartWasRecorded(t *testing.T) {
	channel := &recordingResultChannel{}
	job := NewJobWithConf(TaskJobConfig{
		Trigger:         runOnceTrigger,
		SealedEnvOpener: func(string, string) (map[string]string, error) { return nil, errors.New("wrong agent key") },
	})

	job.processTaskSafe(context.Background(), task.Task{ID: "task-1", ExecutionAttemptID: "attempt-1", Command: "true", SealedEnv: "envelope"}, &fakeTaskReporter{}, channel)

	if got := channel.callLog(); got != "release" {
		t.Fatalf("calls = %s", got)
	}
	if want := (task.RunningAttempt{TaskID: "task-1", ExecutionAttemptID: "attempt-1"}); len(channel.released) != 1 || channel.released[0] != want {
		t.Fatalf("released = %#v", channel.released)
	}
}

func TestTaskJobReleasesARunThatPanickedBeforeItsStartWasRecorded(t *testing.T) {
	channel := &recordingResultChannel{}
	job := NewJobWithConf(TaskJobConfig{
		Trigger:         runOnceTrigger,
		SealedEnvOpener: func(string, string) (map[string]string, error) { panic("opener exploded") },
	})
	pushed := task.Task{ID: "task-1", ExecutionAttemptID: "attempt-1", Command: "true", SealedEnv: "envelope"}
	job.acquireTask(pushed)

	job.processTaskSafe(context.Background(), pushed, &fakeTaskReporter{}, channel)

	if got := channel.callLog(); got != "release" {
		t.Fatalf("calls = %s", got)
	}
	if len(job.RunningTasks()) != 0 {
		t.Fatalf("running tasks = %#v, want none", job.RunningTasks())
	}
}

func TestTryEnqueueReportsWhetherItQueued(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
	pushed := task.Task{ID: "task-1", ExecutionAttemptID: "attempt-1"}

	queued, err := job.TryEnqueue(context.Background(), pushed)
	if err != nil || !queued {
		t.Fatalf("first TryEnqueue = %t, %v; want queued", queued, err)
	}
	queued, err = job.TryEnqueue(context.Background(), pushed)
	if err != nil || queued {
		t.Fatalf("TryEnqueue of an attempt in flight = %t, %v; want not queued", queued, err)
	}
}
