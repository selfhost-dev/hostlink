package taskjob

import (
	"context"
	"encoding/json"
	"fmt"
	"hostlink/app/services/localtaskstore"
	"hostlink/app/services/taskoutput"
	"hostlink/app/services/taskreporter"
	"hostlink/domain/task"
	"hostlink/internal/telemetry"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/labstack/gommon/log"
)

const spoolPollInterval = 50 * time.Millisecond

func (tj *TaskJob) spool(taskID, attemptID string) (taskoutput.Spool, bool) {
	if tj.config.OutputDir == "" {
		return taskoutput.Spool{}, false
	}
	return taskoutput.New(tj.config.OutputDir, taskID, attemptID), true
}

func (tj *TaskJob) openSpool(t task.Task, combined bool) (*taskoutput.Spool, taskoutput.Files) {
	spool, ok := tj.spool(t.ID, t.ExecutionAttemptID)
	if !ok {
		return nil, taskoutput.Files{}
	}
	files, err := spool.Create(combined)
	if err != nil {
		log.Errorf("task %s (execution_attempt_id=%s): output spool not created in %s (%v); running it with pipes, so it dies at its next write if the agent restarts", t.ID, t.ExecutionAttemptID, tj.config.OutputDir, err)
		telemetry.Metric("hostlink.task_runner.spool_unavailable", 1, map[string]any{"task_id": t.ID})
		return nil, taskoutput.Files{}
	}
	return &spool, files
}

type taskRun struct {
	cmd    *exec.Cmd
	once   sync.Once
	exited chan struct{}
	err    error
}

func newTaskRun(cmd *exec.Cmd) *taskRun {
	return &taskRun{cmd: cmd, exited: make(chan struct{})}
}

func (r *taskRun) start() error {
	return r.cmd.Start()
}

func (r *taskRun) watch() {
	r.once.Do(func() {
		go func() {
			r.err = r.cmd.Wait()
			close(r.exited)
		}()
	})
}

func (r *taskRun) wait() error {
	r.watch()
	<-r.exited
	return r.err
}

func (r *taskRun) killUnlessExited() {
	if !isClosed(r.exited) {
		killTaskProcess(r.cmd)
	}
	r.watch()
	<-r.exited
}

func (r *taskRun) detachedBy(ctx context.Context) bool {
	select {
	case <-r.exited:
		return false
	case <-ctx.Done():
		return !isClosed(r.exited)
	}
}

type taskStreams struct {
	stdout, stderr         io.Reader
	stdoutSink, stderrSink io.StringWriter
	collect                func() (string, string)
	close                  func()
}

func openStreams(cmd *exec.Cmd, spool *taskoutput.Spool, files taskoutput.Files, run *taskRun) (taskStreams, error) {
	if spool == nil {
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return taskStreams{}, fmt.Errorf("failed to capture stdout: %w", err)
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			return taskStreams{}, fmt.Errorf("failed to capture stderr: %w", err)
		}
		stdoutSink := taskoutput.NewCapped(taskoutput.MaxFieldBytes)
		stderrSink := taskoutput.NewCapped(taskoutput.MaxFieldBytes)
		return taskStreams{
			stdout: stdout, stderr: stderr, stdoutSink: stdoutSink, stderrSink: stderrSink,
			collect: func() (string, string) { return stdoutSink.String(), stderrSink.String() },
			close:   func() {},
		}, nil
	}
	stdout, err := os.Open(spool.StdoutPath())
	if err != nil {
		return taskStreams{}, fmt.Errorf("failed to capture stdout: %w", err)
	}
	stderr, err := os.Open(spool.StderrPath())
	if err != nil {
		stdout.Close()
		return taskStreams{}, fmt.Errorf("failed to capture stderr: %w", err)
	}
	cmd.Stdout, cmd.Stderr = files.Stdout, files.Stderr
	return taskStreams{
		stdout:     &tailReader{file: stdout, exited: run.exited},
		stderr:     &tailReader{file: stderr, exited: run.exited},
		stdoutSink: io.Discard.(io.StringWriter),
		stderrSink: io.Discard.(io.StringWriter),
		collect: func() (string, string) {
			out, _ := taskoutput.ReadCapped(spool.StdoutPath(), taskoutput.MaxFieldBytes)
			errText, _ := taskoutput.ReadCapped(spool.StderrPath(), taskoutput.MaxFieldBytes)
			return out, errText
		},
		close: func() {
			stdout.Close()
			stderr.Close()
		},
	}, nil
}

type tailReader struct {
	file   *os.File
	exited <-chan struct{}
}

func (r *tailReader) Read(p []byte) (int, error) {
	for {
		exited := isClosed(r.exited)
		n, err := r.file.Read(p)
		if n > 0 || (err != nil && err != io.EOF) {
			return n, err
		}
		if exited {
			return 0, io.EOF
		}
		select {
		case <-r.exited:
		case <-time.After(spoolPollInterval):
		}
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func waitForAdoptedRun(ctx context.Context, run AdoptedRun, spool taskoutput.Spool, spooled bool) error {
	if !spooled {
		return run.Wait(ctx)
	}
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- run.Wait(waitCtx) }()
	ticker := time.NewTicker(spoolPollInterval)
	defer ticker.Stop()
	for {
		if _, ok := spool.ExitCode(); ok {
			return nil
		}
		select {
		case err := <-ended:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func spooledResult(result taskoutput.Result) taskreporter.TaskResult {
	exitErr := ""
	if result.ExitCode != 0 {
		exitErr = fmt.Sprintf("exit status %d", result.ExitCode)
	}
	if result.Combined {
		return taskreporter.TaskResult{Status: "completed", Output: result.Stdout, Error: exitErr, ExitCode: result.ExitCode}
	}
	status := "completed"
	if result.ExitCode != 0 {
		status = "failed"
	}
	errMsg := exitErr
	if result.Stderr != "" {
		errMsg = result.Stderr
	}
	return taskreporter.TaskResult{Status: status, Output: result.Stdout, Error: errMsg, ExitCode: result.ExitCode}
}

// deliverResult sends a run's result as its final through the channel, or over HTTP when there
// is no channel or it fails.
func deliverResult(ctx context.Context, taskID, executionAttemptID string, result taskreporter.TaskResult, tr taskreporter.TaskReporter, channel ResultChannel) {
	if channel != nil && executionAttemptID != "" {
		if payload, err := json.Marshal(result); err == nil {
			err = channel.SendFinal(ctx, localtaskstore.FinalResult{
				MessageID:          messageID(taskID, executionAttemptID, "final", 0),
				TaskID:             taskID,
				ExecutionAttemptID: executionAttemptID,
				Status:             result.Status,
				ExitCode:           result.ExitCode,
				Payload:            string(payload),
			})
			if err == nil {
				return
			}
		}
	}
	if tr == nil {
		return
	}
	result.ExecutionAttemptID = executionAttemptID
	if err := tr.Report(taskID, &result); err != nil {
		log.Errorf("failed to report task %s: %v", taskID, err)
	}
}
