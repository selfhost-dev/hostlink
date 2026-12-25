package taskjob

import (
	"context"
	"encoding/json"
	"fmt"
	"hostlink/app/services/localtaskstore"
	"hostlink/app/services/taskoutput"
	"hostlink/app/services/taskreporter"
	"hostlink/domain/task"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	helperAgentEnv     = "HOSTLINK_TEST_HELPER_AGENT"
	helperOutputDirEnv = "HOSTLINK_TEST_HELPER_OUTPUT_DIR"
	helperScriptEnv    = "HOSTLINK_TEST_HELPER_SCRIPT"
)

func TestHelperAgentProcess(t *testing.T) {
	if os.Getenv(helperAgentEnv) != "1" {
		return
	}
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: os.Getenv(helperOutputDirEnv)})
	job.Register(context.Background(), &fakeTaskFetcher{}, &fakeTaskReporter{}, &fakeResultChannel{})
	if err := job.Enqueue(context.Background(), task.Task{ID: "tsk_restart", ExecutionAttemptID: "att_restart", Command: os.Getenv(helperScriptEnv)}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	time.Sleep(time.Minute)
}

func TestATaskKeepsRunningAndKeepsItsOutputWhenTheAgentExitsMidTask(t *testing.T) {
	outputDir := spoolRoot(t)
	goFile := filepath.Join(t.TempDir(), "go")
	t.Cleanup(func() { _ = os.WriteFile(goFile, nil, 0o600) })
	script := fmt.Sprintf("#!/bin/sh\necho line 1\nwhile [ ! -f %q ]; do sleep 0.05; done\nfor i in 2 3 4 5; do echo line $i; echo err $i >&2; done\nexit 7\n", goFile)
	agent := exec.Command(os.Args[0], "-test.run=^TestHelperAgentProcess$")
	agent.Env = append(os.Environ(), helperAgentEnv+"=1", helperOutputDirEnv+"="+outputDir, helperScriptEnv+"="+script)
	require.NoError(t, agent.Start())
	spool := taskoutput.New(outputDir, "tsk_restart", "att_restart")
	waitForFileContent(t, spool.StdoutPath(), "line 1\n")

	require.NoError(t, agent.Process.Kill())
	_ = agent.Wait()
	require.NoError(t, os.WriteFile(goFile, nil, 0o600))

	assert.Equal(t, 7, waitForSpoolExit(t, spool), "the task ran to its end, not killed by SIGPIPE at its next write")
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
	channel := &fakeResultChannel{}
	reporter := &fakeTaskReporter{}
	job.Adopt([]AdoptedRun{{TaskID: "tsk_restart", ExecutionAttemptID: "att_restart", Wait: neverExits}})
	cancel := job.Register(context.Background(), &fakeTaskFetcher{}, reporter, channel)
	defer func() {
		cancel()
		job.Shutdown()
	}()

	final := waitForFinal(t, channel)
	assert.Equal(t, "tsk_restart", final.TaskID)
	assert.Equal(t, "att_restart", final.ExecutionAttemptID)
	assert.Equal(t, 7, final.ExitCode)
	assert.Equal(t, "failed", final.Status)
	assert.Equal(t, taskreporter.TaskResult{
		Status:   "failed",
		Output:   "line 1\nline 2\nline 3\nline 4\nline 5\n",
		Error:    "err 2\nerr 3\nerr 4\nerr 5\n",
		ExitCode: 7,
	}, decodeFinal(t, final))
	assert.Empty(t, reporter.resultsSnapshot())
	waitForRunningTasks(t, job, []task.RunningAttempt{})
	assertNoSpool(t, spool)
}

func TestTaskOutputGoesToFilesNotPipes(t *testing.T) {
	script := `[ -p /dev/stdout ] && echo out-pipe || echo out-file; [ -p /dev/stderr ] && echo err-pipe >&2 || echo err-file >&2`

	t.Run("result channel", func(t *testing.T) {
		job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: spoolRoot(t)})
		channel := &fakeResultChannel{}

		job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", ExecutionAttemptID: "att_1", Command: script}, &fakeTaskReporter{}, channel)

		require.Len(t, channel.finals, 1)
		result := decodeFinal(t, channel.finals[0])
		assert.Equal(t, "out-file\n", result.Output)
		assert.Equal(t, "err-file\n", result.Error)
	})

	t.Run("http", func(t *testing.T) {
		job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: spoolRoot(t)})
		reporter := &fakeTaskReporter{}

		job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", Command: script}, reporter, nil)

		require.Len(t, reporter.results, 1)
		assert.Equal(t, "out-file\nerr-file\n", reporter.results[0].Output)
	})
}

func TestRunTaskLeavesNoSpoolBehind(t *testing.T) {
	for name, channel := range map[string]ResultChannel{"result channel": &fakeResultChannel{}, "http": nil} {
		t.Run(name, func(t *testing.T) {
			outputDir := spoolRoot(t)
			job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})

			job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", ExecutionAttemptID: "att_1", Command: "echo hi"}, &fakeTaskReporter{}, channel)

			entries, err := os.ReadDir(outputDir)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestTaskJobReportsAFailingScriptsExitCodeAndStderr(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: spoolRoot(t)})
	channel := &fakeResultChannel{}

	job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", ExecutionAttemptID: "att_1", Command: "echo out; echo bad >&2; exit 3"}, &fakeTaskReporter{}, channel)

	require.Len(t, channel.finals, 1)
	assert.Equal(t, 3, channel.finals[0].ExitCode)
	assert.Equal(t, taskreporter.TaskResult{Status: "failed", Output: "out\n", Error: "bad\n", ExitCode: 3}, decodeFinal(t, channel.finals[0]))
}

func TestTaskJobStreamsOutputWrittenWhileTheTaskRuns(t *testing.T) {
	goFile := filepath.Join(t.TempDir(), "go")
	t.Cleanup(func() { _ = os.WriteFile(goFile, nil, 0o600) })
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: spoolRoot(t)})
	channel := &fakeResultChannel{}
	done := make(chan struct{})
	script := fmt.Sprintf("echo first; while [ ! -f %q ]; do sleep 0.05; done; echo second", goFile)

	go func() {
		defer close(done)
		job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", ExecutionAttemptID: "att_1", Command: script}, &fakeTaskReporter{}, channel)
	}()

	waitForOutputs(t, channel, 1)
	assert.Equal(t, "first\n", channel.outputsSnapshot()[0].Payload)
	require.NoError(t, os.WriteFile(goFile, nil, 0o600))
	<-done
	require.Len(t, channel.finals, 1)
	assert.Equal(t, "first\nsecond\n", decodeFinal(t, channel.finals[0]).Output)
}

func TestAdoptedRunWithAnExitInItsSpoolIsReportedWithItsOutputAndExitCode(t *testing.T) {
	outputDir := spoolRoot(t)
	spool := writeSpool(t, outputDir, "tsk_live", "att_live", false, "done\n", "warn\n", "0")
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
	channel := &panickingResultChannel{outcome: localtaskstore.FinalQueuedForWebSocket}
	reporter := &fakeTaskReporter{}
	process := newFakeAdoptedProcess()
	job.Adopt([]AdoptedRun{{TaskID: "tsk_live", ExecutionAttemptID: "att_live", Wait: process.wait}})
	cancel := job.Register(context.Background(), &fakeTaskFetcher{}, reporter, channel)
	defer func() {
		cancel()
		job.Shutdown()
	}()

	close(process.exited)
	final := waitForFinal(t, &channel.fakeResultChannel)

	assert.Equal(t, taskreporter.TaskResult{Status: "completed", Output: "done\n", Error: "warn\n"}, decodeFinal(t, final))
	assert.Empty(t, channel.finalizedAttempts(), "not finalized as interrupted")
	assert.Empty(t, reporter.resultsSnapshot())
	waitForRunningTasks(t, job, []task.RunningAttempt{})
	assertNoSpool(t, spool)
}

func TestAdoptedRunEndsWhenItsExitIsSpooledThoughItsProcessesLinger(t *testing.T) {
	outputDir := spoolRoot(t)
	spool := writeSpool(t, outputDir, "tsk_live", "att_live", false, "out\n", "", "")
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
	channel := &fakeResultChannel{}
	job.Adopt([]AdoptedRun{{TaskID: "tsk_live", ExecutionAttemptID: "att_live", Wait: neverExits}})
	cancel := job.Register(context.Background(), &fakeTaskFetcher{}, &fakeTaskReporter{}, channel)
	defer func() {
		cancel()
		job.Shutdown()
	}()
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, channel.finalsSnapshot(), "no exit yet")

	require.NoError(t, os.WriteFile(spool.ExitPath(), []byte("4\n"), 0o600))

	final := waitForFinal(t, channel)
	assert.Equal(t, 4, final.ExitCode)
	assert.Equal(t, taskreporter.TaskResult{Status: "failed", Output: "out\n", Error: "exit status 4", ExitCode: 4}, decodeFinal(t, final))
}

func TestAdoptedSpooledRunIsReportedOverHTTPWithItsAttempt(t *testing.T) {
	outputDir := spoolRoot(t)
	spool := writeSpool(t, outputDir, "tsk_live", "att_live", true, "mixed\n", "", "2")
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
	reporter := &fakeTaskReporter{}
	process := newFakeAdoptedProcess()
	job.Adopt([]AdoptedRun{{TaskID: "tsk_live", ExecutionAttemptID: "att_live", Wait: process.wait}})
	cancel := job.Register(context.Background(), &fakeTaskFetcher{}, reporter)
	defer func() {
		cancel()
		job.Shutdown()
	}()

	close(process.exited)
	waitForReports(t, reporter, 1)

	assert.Equal(t, taskreporter.TaskResult{Status: "completed", Output: "mixed\n", Error: "exit status 2", ExitCode: 2, ExecutionAttemptID: "att_live"}, *reporter.resultsSnapshot()[0])
	waitForRunningTasks(t, job, []task.RunningAttempt{})
	assertNoSpool(t, spool)
}

func TestAdoptedSpooledRunWhoseFinalIsNotDeliveredGoesOverHTTP(t *testing.T) {
	outputDir := spoolRoot(t)
	writeSpool(t, outputDir, "tsk_live", "att_live", false, "out\n", "", "0")
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
	reporter := &fakeTaskReporter{}
	channel := &fakeResultChannel{finalErr: fmt.Errorf("websocket result channel is disabled")}
	job.Adopt([]AdoptedRun{{TaskID: "tsk_live", ExecutionAttemptID: "att_live", Wait: neverExits}})
	cancel := job.Register(context.Background(), &fakeTaskFetcher{}, reporter, channel)
	defer func() {
		cancel()
		job.Shutdown()
	}()

	waitForReports(t, reporter, 1)

	assert.Equal(t, taskreporter.TaskResult{Status: "completed", Output: "out\n", ExecutionAttemptID: "att_live"}, *reporter.resultsSnapshot()[0])
}

func TestAdoptedRunWhoseSpoolHasNoExitIsReportedInterrupted(t *testing.T) {
	outputDir := spoolRoot(t)
	spool := writeSpool(t, outputDir, "tsk_live", "att_live", false, "partial\n", "", "")
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
	reporter := &fakeTaskReporter{}
	process := newFakeAdoptedProcess()
	job.Adopt([]AdoptedRun{{TaskID: "tsk_live", ExecutionAttemptID: "att_live", Wait: process.wait}})
	cancel := job.Register(context.Background(), &fakeTaskFetcher{}, reporter)
	defer func() {
		cancel()
		job.Shutdown()
	}()

	close(process.exited)
	waitForReports(t, reporter, 1)

	result := reporter.resultsSnapshot()[0]
	assert.Equal(t, localtaskstore.AdoptedRunError, result.Error)
	assert.Equal(t, -1, result.ExitCode)
	waitForRunningTasks(t, job, []task.RunningAttempt{})
	assertNoSpool(t, spool)
}

func TestAdoptedSpooledRunOnShutdownKeepsItsSpool(t *testing.T) {
	outputDir := spoolRoot(t)
	spool := writeSpool(t, outputDir, "tsk_live", "att_live", false, "partial\n", "", "")
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
	job.Adopt([]AdoptedRun{{TaskID: "tsk_live", ExecutionAttemptID: "att_live", Wait: neverExits}})
	cancel := job.Register(context.Background(), &fakeTaskFetcher{}, &fakeTaskReporter{})

	cancel()
	job.Shutdown()

	_, err := os.Stat(spool.StdoutPath())
	assert.NoError(t, err, "the next agent process adopts the run again")
}

func neverExits(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func writeSpool(t *testing.T, root, taskID, attemptID string, combined bool, stdout, stderr, exit string) taskoutput.Spool {
	t.Helper()
	spool := taskoutput.New(root, taskID, attemptID)
	files, err := spool.Create(combined)
	require.NoError(t, err)
	_, err = files.Stdout.WriteString(stdout)
	require.NoError(t, err)
	_, err = files.Stderr.WriteString(stderr)
	require.NoError(t, err)
	files.Close()
	if exit != "" {
		require.NoError(t, os.WriteFile(spool.ExitPath(), []byte(exit+"\n"), 0o600))
	}
	return spool
}

func assertNoSpool(t *testing.T, spool taskoutput.Spool) {
	t.Helper()
	_, err := os.Stat(spool.Dir())
	assert.True(t, os.IsNotExist(err), "spool %s left behind", spool.Dir())
}

func decodeFinal(t *testing.T, final localtaskstore.FinalResult) taskreporter.TaskResult {
	t.Helper()
	var result taskreporter.TaskResult
	require.NoError(t, json.Unmarshal([]byte(final.Payload), &result))
	return result
}

func waitForFinal(t *testing.T, channel *fakeResultChannel) localtaskstore.FinalResult {
	t.Helper()
	deadline := time.Now().Add(waitForReportsDeadline)
	for time.Now().Before(deadline) {
		if finals := channel.finalsSnapshot(); len(finals) > 0 {
			return finals[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no final sent")
	return localtaskstore.FinalResult{}
}

func waitForFileContent(t *testing.T, path, prefix string) {
	t.Helper()
	deadline := time.Now().Add(waitForReportsDeadline)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil && strings.HasPrefix(string(data), prefix) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s never started with %q", path, prefix)
}

func waitForSpoolExit(t *testing.T, spool taskoutput.Spool) int {
	t.Helper()
	deadline := time.Now().Add(waitForReportsDeadline)
	for time.Now().Before(deadline) {
		if code, ok := spool.ExitCode(); ok {
			return code
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the task never spooled its exit code")
	return 0
}

func (f *fakeResultChannel) finalsSnapshot() []localtaskstore.FinalResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]localtaskstore.FinalResult(nil), f.finals...)
}

func (f *fakeResultChannel) outputsSnapshot() []localtaskstore.OutputChunk {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]localtaskstore.OutputChunk(nil), f.outputs...)
}

func TestTaskJobReportsAFailingScriptsExitCodeOverHTTP(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: spoolRoot(t)})
	reporter := &fakeTaskReporter{}

	job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", Command: "echo a; echo b >&2; exit 4"}, reporter, nil)

	require.Len(t, reporter.results, 1)
	assert.Equal(t, taskreporter.TaskResult{Status: "completed", Output: "a\nb\n", Error: "exit status 4", ExitCode: 4}, *reporter.results[0])
}

func TestTaskJobReportsAScriptKilledByASignalWithTheShellsExitCode(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: spoolRoot(t)})
	channel := &fakeResultChannel{}

	job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", ExecutionAttemptID: "att_1", Command: "echo before; kill -9 $$"}, &fakeTaskReporter{}, channel)

	require.Len(t, channel.finals, 1)
	assert.Equal(t, 137, channel.finals[0].ExitCode)
	result := decodeFinal(t, channel.finals[0])
	assert.Equal(t, "failed", result.Status)
	assert.Equal(t, "before\n", result.Output)
}

func spoolRoot(t *testing.T) string {
	return filepath.Join(t.TempDir(), "task_output")
}
