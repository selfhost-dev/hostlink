package taskjob

import (
	"context"
	"fmt"
	"hostlink/app/services/localtaskstore"
	"hostlink/domain/task"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestRunningTasksListsAPollLoopRunBesideAPushedTask: an HTTP poll tick runs its task inline
// while the queue consumer runs a pushed one, so two attempts run at once and both must be
// listed (selfhost #7740).
func TestRunningTasksListsAPollLoopRunBesideAPushedTask(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "release")
	// Bounded (about 30 s), so a script never outlives a failed test.
	waitForGate := fmt.Sprintf("i=0; while [ ! -f %q ] && [ $i -lt 3000 ]; do sleep 0.01; i=$((i+1)); done", gate)
	fetcher := &fakeTaskFetcher{tasks: []task.Task{{ID: "tsk_polled", ExecutionAttemptID: "att_polled", Command: waitForGate, Status: "pending"}}}
	reporter := &fakeTaskReporter{}
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})

	cancel := job.Register(context.Background(), fetcher, reporter)
	defer func() {
		cancel()
		job.Shutdown()
	}()
	// Deferred after Shutdown's, so it runs first: a failed wait releases both scripts before
	// Shutdown waits for them, instead of hanging until the package timeout.
	defer func() { _ = os.WriteFile(gate, nil, 0o600) }()
	if err := job.Enqueue(context.Background(), task.Task{ID: "tsk_pushed", ExecutionAttemptID: "att_pushed", Command: waitForGate, Status: "pending"}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	want := []task.RunningAttempt{
		{TaskID: "tsk_polled", ExecutionAttemptID: "att_polled"},
		{TaskID: "tsk_pushed", ExecutionAttemptID: "att_pushed"},
	}
	waitForRunningTasks(t, job, want)

	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatalf("release gate: %v", err)
	}
	waitForReports(t, reporter, 2)
	waitForRunningTasks(t, job, []task.RunningAttempt{})
}

// TestRunningTasksListsAQueuedTaskBeforeItStarts: the reservation is taken at Enqueue, so a
// task waiting in the queue is listed too.
func TestRunningTasksListsAQueuedTaskBeforeItStarts(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})

	if err := job.Enqueue(context.Background(), task.Task{ID: "tsk_queued", ExecutionAttemptID: "att_queued"}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	got := job.RunningTasks()
	want := []task.RunningAttempt{{TaskID: "tsk_queued", ExecutionAttemptID: "att_queued"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("running tasks = %#v, want %#v", got, want)
	}
}

// TestRunningTasksKeepsTheAttemptBeingRunWhenADuplicateArrives: a second delivery of a task
// already held is skipped, so the attempt listed stays the one the runner holds.
func TestRunningTasksKeepsTheAttemptBeingRunWhenADuplicateArrives(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})

	for _, attempt := range []string{"att_first", "att_second"} {
		if err := job.Enqueue(context.Background(), task.Task{ID: "tsk_dup", ExecutionAttemptID: attempt}); err != nil {
			t.Fatalf("enqueue %s: %v", attempt, err)
		}
	}

	got := job.RunningTasks()
	if len(got) != 1 || got[0].ExecutionAttemptID != "att_first" {
		t.Fatalf("running tasks = %#v, want only att_first", got)
	}
}

func TestRunningTasksOfAnIdleRunnerIsAnEmptyList(t *testing.T) {
	got := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger}).RunningTasks()

	if got == nil || len(got) != 0 {
		t.Fatalf("running tasks = %#v, want an empty, non-nil list", got)
	}
}

// TestRunningTasksIsSafeBesideEnqueueAndRuns reads the list while tasks are enqueued and run
// (run with -race).
func TestRunningTasksIsSafeBesideEnqueueAndRuns(t *testing.T) {
	reporter := &fakeTaskReporter{}
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
	cancel := job.Register(context.Background(), &fakeTaskFetcher{}, reporter)
	defer func() {
		cancel()
		job.Shutdown()
	}()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			_ = job.Enqueue(context.Background(), task.Task{ID: fmt.Sprintf("tsk_%d", i), ExecutionAttemptID: fmt.Sprintf("att_%d", i), Command: "true"})
		}(i)
		go func() {
			defer wg.Done()
			_ = job.RunningTasks()
		}()
	}
	wg.Wait()
	waitForReports(t, reporter, 8)
	waitForRunningTasks(t, job, []task.RunningAttempt{})
}

// TestProcessTaskSafeFinalizesTheAttemptAfterAPanic: a recovered panic ends the run, so the
// local record must not stay "running" for every later hello to name (selfhost #7740).
func TestProcessTaskSafeFinalizesTheAttemptAfterAPanic(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
	channel := &panickingResultChannel{job: job, outcome: localtaskstore.FinalQueuedForWebSocket}
	pushed := task.Task{ID: "tsk_panic", ExecutionAttemptID: "att_panic", Command: "true"}
	if !job.acquireTask(pushed) {
		t.Fatal("acquire failed")
	}

	job.processTaskSafe(context.Background(), pushed, &fakeTaskReporter{}, channel)

	finalized := channel.finalizedAttempts()
	if len(finalized) != 1 || finalized[0] != (task.RunningAttempt{TaskID: "tsk_panic", ExecutionAttemptID: "att_panic"}) {
		t.Fatalf("finalized = %#v, want tsk_panic/att_panic once", finalized)
	}
	listed := channel.listedWhileFinalizing()
	if len(listed) != 1 || listed[0] != (task.RunningAttempt{TaskID: "tsk_panic", ExecutionAttemptID: "att_panic"}) {
		t.Fatalf("running tasks while finalizing = %#v, want the attempt still listed", listed)
	}
	if got := job.RunningTasks(); len(got) != 0 {
		t.Fatalf("running tasks after panic = %#v, want none", got)
	}
}

// TestProcessTaskSafeSurvivesAFinalizerThatPanics: the recovery path must not take the runner
// goroutine down with it.
func TestProcessTaskSafeSurvivesAFinalizerThatPanics(t *testing.T) {
	channel := &panickingResultChannel{finalizerPanics: true}
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
	pushed := task.Task{ID: "tsk_panic", ExecutionAttemptID: "att_panic", Command: "true"}
	job.acquireTask(pushed)

	job.processTaskSafe(context.Background(), pushed, &fakeTaskReporter{}, channel)

	if len(channel.finalizedAttempts()) != 1 {
		t.Fatalf("finalizer calls = %d, want 1", len(channel.finalizedAttempts()))
	}
}

// TestProcessTaskSafeDoesNotFinalizeAnAttemptlessRun: a run with no attempt ID has no local
// record to finalize.
func TestProcessTaskSafeDoesNotFinalizeAnAttemptlessRun(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{
		Trigger: runOnceTrigger,
		SealedEnvOpener: func(sealed, taskID string) (map[string]string, error) {
			panic("opener exploded")
		},
	})
	channel := &panickingResultChannel{}
	polled := task.Task{ID: "tsk_polled", Command: "true", SealedEnv: "sealed"}
	job.acquireTask(polled)

	job.processTaskSafe(context.Background(), polled, &fakeTaskReporter{}, channel)

	if len(channel.finalizedAttempts()) != 0 {
		t.Fatalf("finalized = %#v, want none", channel.finalizedAttempts())
	}
}

// panickingResultChannel panics when the run reports its start (after waitForFile is written,
// when set), and records what the runner asks it to finalize and, when job is set, what the
// runner lists meanwhile.
type panickingResultChannel struct {
	fakeResultChannel
	job             *TaskJob
	listed          []task.RunningAttempt
	waitForFile     string
	finalizerPanics bool
	outcome         localtaskstore.FinalOutcome
	finalizeMu      sync.Mutex
	finalized       []task.RunningAttempt
}

func (p *panickingResultChannel) SendStarted(ctx context.Context, receipt localtaskstore.TaskReceipt) error {
	if p.waitForFile != "" {
		deadline := time.Now().Add(waitForReportsDeadline)
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(p.waitForFile); err == nil && len(data) > 0 && data[len(data)-1] == '\n' {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	panic("result channel exploded")
}

func (p *panickingResultChannel) FinalizeAbandonedRun(ctx context.Context, taskID, executionAttemptID string, why localtaskstore.Interruption) (localtaskstore.FinalOutcome, error) {
	p.finalizeMu.Lock()
	p.finalized = append(p.finalized, task.RunningAttempt{TaskID: taskID, ExecutionAttemptID: executionAttemptID})
	if p.job != nil {
		p.listed = p.job.RunningTasks()
	}
	p.finalizeMu.Unlock()
	if p.finalizerPanics {
		panic("finalizer exploded")
	}
	return p.outcome, nil
}

func (p *panickingResultChannel) finalizedAttempts() []task.RunningAttempt {
	p.finalizeMu.Lock()
	defer p.finalizeMu.Unlock()
	return append([]task.RunningAttempt(nil), p.finalized...)
}

func (p *panickingResultChannel) listedWhileFinalizing() []task.RunningAttempt {
	p.finalizeMu.Lock()
	defer p.finalizeMu.Unlock()
	return append([]task.RunningAttempt(nil), p.listed...)
}

func waitForRunningTasks(t *testing.T, job *TaskJob, want []task.RunningAttempt) {
	t.Helper()
	deadline := time.Now().Add(waitForReportsDeadline)
	var got []task.RunningAttempt
	for time.Now().Before(deadline) {
		got = job.RunningTasks()
		if fmt.Sprint(got) == fmt.Sprint(want) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("running tasks = %#v, want %#v", got, want)
}

// TestProcessTaskSafeKillsTheScriptAndItsChildrenWhenTheRunPanicsAfterItStarted: the attempt is
// finalized as interrupted, so neither the script nor a process it started may go on running.
// The script runs in its own process group, which the kill reaches whether or not /bin/sh execs
// the script in place; systemd-run is not usable here (macOS, CI containers), so the plain
// /bin/sh path runs.
func TestProcessTaskSafeKillsTheScriptAndItsChildrenWhenTheRunPanicsAfterItStarted(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	channel := &panickingResultChannel{waitForFile: pidFile}
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
	script := fmt.Sprintf("#!/bin/sh\nsleep 30 &\necho $! > %q\necho $$ > %q\nwait\n", childFile, pidFile)
	pushed := task.Task{ID: "tsk_panic", ExecutionAttemptID: "att_panic", Command: script}
	job.acquireTask(pushed)

	job.processTaskSafe(context.Background(), pushed, &fakeTaskReporter{}, channel)

	for _, file := range []string{pidFile, childFile} {
		pid := readPID(t, file)
		if !waitForProcessGone(pid, 5*time.Second) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d (%s) still running after the panic", pid, filepath.Base(file))
		}
	}
}

func readPID(t *testing.T, file string) int {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", data, err)
	}
	return pid
}

// waitForProcessGone polls until pid no longer exists. A killed orphan is a zombie until init
// reaps it, which signal 0 still finds.
func waitForProcessGone(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// TestRunTaskMarksTheScriptsEnvironment: an agent that restarts finds the runs its previous
// process left behind by these entries (selfhost #7778).
func TestRunTaskMarksTheScriptsEnvironment(t *testing.T) {
	reporter := &fakeTaskReporter{}
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
	marked := task.Task{ID: "tsk_env", ExecutionAttemptID: "att_env", Command: `printf '%s|%s|%s' "$HOSTLINK_TASK_ID" "$HOSTLINK_EXECUTION_ATTEMPT_ID" "$HOSTLINK_AGENT_PID"`}

	job.processTaskSafe(context.Background(), marked, reporter, nil)

	results := reporter.resultsSnapshot()
	want := fmt.Sprintf("tsk_env|att_env|%d", os.Getpid())
	if len(results) != 1 || results[0].Output != want {
		t.Fatalf("results = %#v, want output %q", results, want)
	}
}

// TestProcessTaskSafeReportsAPanicOverHTTPWhenTheWebSocketWillNotDeliverIt: with WebSocket
// results off the final only sits in the outbox, so it goes over HTTP too (selfhost #7778).
func TestProcessTaskSafeReportsAPanicOverHTTPWhenTheWebSocketWillNotDeliverIt(t *testing.T) {
	for name, channel := range map[string]*panickingResultChannel{
		"results off":       {outcome: localtaskstore.FinalQueuedLocally},
		"finalizer panics":  {finalizerPanics: true},
		"delivered over ws": {outcome: localtaskstore.FinalQueuedForWebSocket},
		"record had ended":  {outcome: localtaskstore.FinalNotQueued},
		"never a record":    {outcome: localtaskstore.FinalNoRecord},
	} {
		t.Run(name, func(t *testing.T) {
			job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
			reporter := &fakeTaskReporter{}
			pushed := task.Task{ID: "tsk_panic", ExecutionAttemptID: "att_panic", Command: "true"}
			job.acquireTask(pushed)

			job.processTaskSafe(context.Background(), pushed, reporter, channel)

			results := reporter.resultsSnapshot()
			wantHTTP := name == "results off" || name == "finalizer panics" || name == "never a record"
			if wantHTTP != (len(results) == 1) {
				t.Fatalf("http reports = %#v, want one: %t", results, wantHTTP)
			}
			if wantHTTP && (results[0].Status != "failed" || results[0].Error != localtaskstore.AbandonedRunError || results[0].ExecutionAttemptID != "att_panic" || results[0].InterruptReason != "agent_panic") {
				t.Fatalf("http report = %#v", results[0])
			}
		})
	}
}

// TestRunTaskMarkersWinOverTheSealedEnv: a sealed env cannot pass a run off as another task's.
func TestRunTaskMarkersWinOverTheSealedEnv(t *testing.T) {
	reporter := &fakeTaskReporter{}
	job := NewJobWithConf(TaskJobConfig{
		Trigger: runOnceTrigger,
		SealedEnvOpener: func(sealed, taskID string) (map[string]string, error) {
			return map[string]string{"HOSTLINK_TASK_ID": "tsk_forged", "HOSTLINK_EXECUTION_ATTEMPT_ID": "att_forged", "HOSTLINK_AGENT_PID": "1"}, nil
		},
	})
	marked := task.Task{ID: "tsk_env", ExecutionAttemptID: "att_env", SealedEnv: "sealed", Command: `printf '%s|%s|%s' "$HOSTLINK_TASK_ID" "$HOSTLINK_EXECUTION_ATTEMPT_ID" "$HOSTLINK_AGENT_PID"`}

	job.processTaskSafe(context.Background(), marked, reporter, nil)

	results := reporter.resultsSnapshot()
	want := fmt.Sprintf("tsk_env|att_env|%d", os.Getpid())
	if len(results) != 1 || results[0].Output != want {
		t.Fatalf("results = %#v, want output %q", results, want)
	}
}
