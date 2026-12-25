package taskjob

import (
	"context"
	"encoding/json"
	"fmt"
	"hostlink/app/services/localtaskstore"
	"hostlink/app/services/taskoutput"
	"hostlink/app/services/taskreporter"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/labstack/gommon/log"
)

const spoolPollInterval = 50 * time.Millisecond

func (tj *TaskJob) spool(taskID, attemptID string) taskoutput.Spool {
	return taskoutput.New(tj.config.OutputDir, taskID, attemptID)
}

type spooledRun struct {
	cmd    *exec.Cmd
	exited chan struct{}
	err    error
}

func startSpooled(cmd *exec.Cmd, files taskoutput.Files) (*spooledRun, error) {
	cmd.Stdout, cmd.Stderr = files.Stdout, files.Stderr
	err := cmd.Start()
	files.Close()
	if err != nil {
		return nil, err
	}
	run := &spooledRun{cmd: cmd, exited: make(chan struct{})}
	go func() {
		run.err = cmd.Wait()
		close(run.exited)
	}()
	return run, nil
}

func (r *spooledRun) wait() error {
	<-r.exited
	return r.err
}

func (r *spooledRun) killUnlessExited() {
	select {
	case <-r.exited:
	default:
		killTaskProcess(r.cmd)
		<-r.exited
	}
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

func waitForAdoptedRun(ctx context.Context, run AdoptedRun, spool taskoutput.Spool) error {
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

func deliverAdoptedResult(ctx context.Context, run AdoptedRun, result taskreporter.TaskResult, tr taskreporter.TaskReporter, channel ResultChannel) {
	if channel != nil && run.ExecutionAttemptID != "" {
		if payload, err := json.Marshal(result); err == nil {
			err = channel.SendFinal(ctx, localtaskstore.FinalResult{
				MessageID:          messageID(run.TaskID, run.ExecutionAttemptID, "final", 0),
				TaskID:             run.TaskID,
				ExecutionAttemptID: run.ExecutionAttemptID,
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
	result.ExecutionAttemptID = run.ExecutionAttemptID
	if err := tr.Report(run.TaskID, &result); err != nil {
		log.Errorf("failed to report adopted task %s: %v", run.TaskID, err)
	}
}
