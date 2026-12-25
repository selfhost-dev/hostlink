package taskjob

import (
	"context"
	"errors"
	"fmt"
	"hostlink/app/services/localtaskstore"
	"hostlink/app/services/taskoutput"
	"hostlink/app/services/taskreporter"
	"hostlink/domain/task"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTaskRunsWithPipesWhenItsSpoolCannotBeCreated(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocked, nil, 0o600))
	outputDir := filepath.Join(blocked, "task_output")
	script := `[ -p /dev/stdout ] && echo out-pipe || echo out-file; exit 2`

	t.Run("result channel", func(t *testing.T) {
		job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
		channel := &fakeResultChannel{}

		job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", ExecutionAttemptID: "att_1", Command: script}, &fakeTaskReporter{}, channel)

		require.Len(t, channel.finals, 1)
		assert.Equal(t, taskreporter.TaskResult{Status: "failed", Output: "out-pipe\n", Error: "exit status 2", ExitCode: 2}, decodeFinal(t, channel.finals[0]))
	})

	t.Run("http", func(t *testing.T) {
		job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
		reporter := &fakeTaskReporter{}

		job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", Command: script}, reporter, nil)

		require.Len(t, reporter.results, 1)
		assert.Equal(t, taskreporter.TaskResult{Status: "completed", Output: "out-pipe\n", Error: "exit status 2", ExitCode: 2}, *reporter.results[0])
	})
}

func TestTaskJobWithoutAnOutputDirRunsWithPipes(t *testing.T) {
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger})
	reporter := &fakeTaskReporter{}

	job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", Command: `[ -p /dev/stdout ] && echo pipe || echo file`}, reporter, nil)

	require.Len(t, reporter.results, 1)
	assert.Equal(t, "pipe\n", reporter.results[0].Output)
}

func TestLargeOutputIsCappedOnEveryPath(t *testing.T) {
	script := fmt.Sprintf("head -c %d /dev/zero | tr '\\0' a; head -c %d /dev/zero | tr '\\0' b >&2", 3*taskoutput.MaxFieldBytes, 3*taskoutput.MaxFieldBytes)
	bound := taskoutput.MaxFieldBytes
	for name, outputDir := range map[string]string{"spool": spoolRoot(t), "pipes": ""} {
		t.Run(name+" result channel", func(t *testing.T) {
			job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
			channel := &fakeResultChannel{}

			job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", ExecutionAttemptID: "att_1", Command: script}, &fakeTaskReporter{}, channel)

			require.Len(t, channel.finals, 1)
			result := decodeFinal(t, channel.finals[0])
			assert.LessOrEqual(t, len(result.Output), bound)
			assert.LessOrEqual(t, len(result.Error), bound)
			assert.Contains(t, result.Output, "bytes of output truncated]")
			assert.Contains(t, result.Error, "bytes of output truncated]")
			assert.True(t, strings.HasPrefix(result.Output, "aaaa") && strings.HasSuffix(result.Output, "aaaa"))
			assert.True(t, strings.HasPrefix(result.Error, "bbbb") && strings.HasSuffix(result.Error, "bbbb"))
		})
		t.Run(name+" http", func(t *testing.T) {
			job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
			reporter := &fakeTaskReporter{}

			job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", Command: script}, reporter, nil)

			require.Len(t, reporter.results, 1)
			assert.LessOrEqual(t, len(reporter.results[0].Output), bound)
			assert.Contains(t, reporter.results[0].Output, "bytes of output truncated]")
		})
	}
}

func TestAdoptedRunWithAHugeSpoolIsReportedBoundedAndItsSpoolRemoved(t *testing.T) {
	outputDir := spoolRoot(t)
	spool := writeSpool(t, outputDir, "tsk_big", "att_big", false, strings.Repeat("z", 4*taskoutput.MaxFieldBytes), "", "0")
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
	channel := &fakeResultChannel{}
	job.Adopt([]AdoptedRun{{TaskID: "tsk_big", ExecutionAttemptID: "att_big", Wait: neverExits}})
	cancel := job.Register(context.Background(), &fakeTaskFetcher{}, &fakeTaskReporter{}, channel)
	defer func() {
		cancel()
		job.Shutdown()
	}()

	final := waitForFinal(t, channel)

	result := decodeFinal(t, final)
	assert.Contains(t, result.Output, "bytes of output truncated]")
	assert.LessOrEqual(t, len(final.Payload), 2*taskoutput.MaxFieldBytes)
	waitForRunningTasks(t, job, []task.RunningAttempt{})
	assertNoSpool(t, spool)
}

func TestAgentShutdownLeavesASpooledRunAndItsSpoolForTheNextAgent(t *testing.T) {
	outputDir := spoolRoot(t)
	goFile := filepath.Join(t.TempDir(), "go")
	t.Cleanup(func() { _ = os.WriteFile(goFile, nil, 0o600) })
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
	channel := &fakeResultChannel{}
	reporter := &fakeTaskReporter{}
	spool := taskoutput.New(outputDir, "tsk_1", "att_1")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	script := fmt.Sprintf("echo first; while [ ! -f %q ]; do sleep 0.05; done; echo second; exit 6", goFile)

	go func() {
		defer close(done)
		job.processTaskSafe(ctx, task.Task{ID: "tsk_1", ExecutionAttemptID: "att_1", Command: script}, reporter, channel)
	}()
	waitForOutputs(t, channel, 1)
	cancel()

	select {
	case <-done:
	case <-time.After(waitForReportsDeadline):
		t.Fatal("the runner kept waiting for the run after shutdown")
	}
	assert.Empty(t, channel.finalsSnapshot())
	assert.Empty(t, reporter.resultsSnapshot())
	scripts, err := filepath.Glob(filepath.Join(spool.Dir(), "*_script.sh"))
	require.NoError(t, err)
	assert.Len(t, scripts, 1, "the run's private script stays in its spool for the next agent")
	require.NoError(t, os.WriteFile(goFile, nil, 0o600))
	assert.Equal(t, 6, waitForSpoolExit(t, spool), "the run was not killed")
	result, ok := spool.Result()
	require.True(t, ok)
	assert.Equal(t, "first\nsecond\n", result.Stdout)
}

func TestTheTaskScriptIsPrivate(t *testing.T) {
	script := `printf '%s\n' "$0"; ls -l "$0" | cut -c1-10`
	for name, outputDir := range map[string]string{"spool": spoolRoot(t), "pipes": ""} {
		t.Run(name, func(t *testing.T) {
			job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputDir: outputDir})
			reporter := &fakeTaskReporter{}

			job.processTaskSafe(context.Background(), task.Task{ID: "tsk_1", ExecutionAttemptID: "att_1", Command: script}, reporter, nil)

			require.Len(t, reporter.results, 1)
			lines := strings.Split(strings.TrimSpace(reporter.results[0].Output), "\n")
			require.Len(t, lines, 2, reporter.results[0].Output)
			assert.Equal(t, "-rwx------", lines[1])
			wantDir := filepath.Clean(os.TempDir())
			if outputDir != "" {
				wantDir = taskoutput.New(outputDir, "tsk_1", "att_1").Dir()
			}
			assert.Equal(t, wantDir, filepath.Dir(lines[0]))
			_, err := os.Stat(lines[0])
			assert.True(t, os.IsNotExist(err), "the script is removed after the run")
		})
	}
}

type failingOutputChannel struct {
	fakeResultChannel
	largest int
	last    string
}

func (f *failingOutputChannel) SendOutput(ctx context.Context, chunk localtaskstore.OutputChunk) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.largest = max(f.largest, len(chunk.Payload))
	f.last = chunk.Payload
	return errors.New("websocket result channel is disabled")
}

func TestCaptureStreamBoundsItsPendingOutputWhileSendsFail(t *testing.T) {
	reader, writer := io.Pipe()
	channel := &failingOutputChannel{}
	job := NewJobWithConf(TaskJobConfig{Trigger: runOnceTrigger, OutputFlushInterval: time.Hour, OutputFlushThreshold: 16 * 1024})
	done := make(chan struct{})
	go func() {
		job.captureStream(context.Background(), task.Task{ID: "tsk_1", ExecutionAttemptID: "att_1"}, "stdout", reader, io.Discard.(io.StringWriter), channel)
		close(done)
	}()

	block := []byte(strings.Repeat("p", 64*1024))
	for i := 0; i < 48; i++ {
		_, err := writer.Write(block)
		require.NoError(t, err)
	}
	_, err := writer.Write([]byte("END"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	<-done

	assert.LessOrEqual(t, channel.largest, taskoutput.MaxFieldBytes)
	assert.True(t, strings.HasSuffix(channel.last, "END"))
}
