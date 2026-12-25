// Package taskjob implements the jobs queue which will poll the data from a
// remote endpoint
package taskjob

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hostlink/app/services/localtaskstore"
	"hostlink/app/services/taskfetcher"
	"hostlink/app/services/taskoutput"
	"hostlink/app/services/taskreporter"
	"hostlink/config/appconf"
	"hostlink/domain/task"
	"hostlink/internal/crypto"
	"hostlink/internal/telemetry"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/labstack/gommon/log"
)

type TriggerFunc func(context.Context, func() error)

type PollingGate interface {
	ShouldPoll() bool
}

// SealedEnvOpener opens a task's sealed env (selfhost #3168) into its environment variables.
type SealedEnvOpener func(sealed, taskID string) (map[string]string, error)

type TaskJobConfig struct {
	Trigger              TriggerFunc
	OutputFlushInterval  time.Duration
	OutputFlushThreshold int
	PollingGate          PollingGate
	SealedEnvOpener      SealedEnvOpener
	OutputDir            string
}

type ResultChannel interface {
	SendStarted(context.Context, localtaskstore.TaskReceipt) error
	SendOutput(context.Context, localtaskstore.OutputChunk) error
	SendFinal(context.Context, localtaskstore.FinalResult) error
}

type TaskJob struct {
	config     TaskJobConfig
	enqueueCh  chan task.Task
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	inFlightMu sync.Mutex
	// inFlight maps each reserved task ID to the execution attempt ID it was reserved with.
	inFlight map[string]string
	// adopted are runs of a previous agent process, reserved by Adopt and watched from Register.
	adoptedMu sync.Mutex
	adopted   []AdoptedRun
}

func New() *TaskJob {
	return NewJobWithConf(TaskJobConfig{
		Trigger: Trigger,
	})
}

func NewJobWithConf(cfg TaskJobConfig) *TaskJob {
	if cfg.Trigger == nil {
		cfg.Trigger = Trigger
	}
	if cfg.OutputFlushInterval == 0 {
		cfg.OutputFlushInterval = 100 * time.Millisecond
	}
	if cfg.OutputFlushThreshold == 0 {
		cfg.OutputFlushThreshold = 16 * 1024
	}
	if cfg.SealedEnvOpener == nil {
		cfg.SealedEnvOpener = defaultSealedEnvOpener
	}

	return &TaskJob{
		config:    cfg,
		enqueueCh: make(chan task.Task, 16),
		inFlight:  make(map[string]string),
	}
}

// acquireTask reserves a task ID for execution. It returns false if the
// task is already queued or running. Reservation happens at Enqueue time
// (not just when execution actually starts) so that repeated calls from any
// source — WebSocket push, HTTP polling, or heartbeat responses — can't pile
// up duplicate, not-yet-started copies of the same task in the queue.
func (tj *TaskJob) acquireTask(t task.Task) bool {
	tj.inFlightMu.Lock()
	defer tj.inFlightMu.Unlock()
	if _, running := tj.inFlight[t.ID]; running {
		return false
	}
	tj.inFlight[t.ID] = t.ExecutionAttemptID
	return true
}

func (tj *TaskJob) releaseTask(taskID string) {
	tj.inFlightMu.Lock()
	defer tj.inFlightMu.Unlock()
	delete(tj.inFlight, taskID)
}

func (tj *TaskJob) Register(ctx context.Context, tf taskfetcher.TaskFetcher, tr taskreporter.TaskReporter, channels ...ResultChannel) context.CancelFunc {
	ctx, cancel := context.WithCancel(ctx)
	tj.cancel = cancel
	var channel ResultChannel
	if len(channels) > 0 {
		channel = channels[0]
	}
	tj.watchAdoptedRuns(ctx, tr, channel)
	tj.wg.Add(1)
	go func() {
		defer tj.wg.Done()
		for {
			select {
			case queued := <-tj.enqueueCh:
				tj.processTaskSafe(ctx, queued, tr, channel)
			case <-ctx.Done():
				return
			}
		}
	}()
	tj.wg.Add(1)
	go func() {
		defer tj.wg.Done()
		tj.config.Trigger(ctx, func() error {
			if tj.config.PollingGate != nil && !tj.config.PollingGate.ShouldPoll() {
				return nil
			}
			allTasks, err := tf.Fetch()
			if err != nil {
				return err
			}
			incompleteTasks := []task.Task{}
			for _, task := range allTasks {
				if task.Status != "completed" {
					incompleteTasks = append(incompleteTasks, task)
				}
			}
			for _, t := range incompleteTasks {
				if !tj.acquireTask(t) {
					log.Infof("task %s already in flight, skipping duplicate poll dispatch (execution_attempt_id=%s)", t.ID, t.ExecutionAttemptID)
					continue
				}
				tj.processTaskSafe(ctx, t, tr, channel)
			}
			return nil
		})
	}()
	return cancel
}

// Enqueue queues a task for execution. It is the single dedup choke point
// for all three task sources (WebSocket push, HTTP polling, heartbeat
// responses): a task ID already queued or currently running is skipped
// silently rather than queued again. Without this, a task that hasn't yet
// reported "started" back to the control plane (e.g. anything delivered
// without an execution_attempt_id) keeps looking "pending" to every caller
// that re-checks it — heartbeat ticks every 5s — and each one would queue
// another duplicate run of the same (possibly destructive) command.
func (tj *TaskJob) Enqueue(ctx context.Context, t task.Task) error {
	_, err := tj.TryEnqueue(ctx, t)
	return err
}

// TryEnqueue is Enqueue reporting whether it queued the task: false, with no error, when the
// task ID was already queued or running.
func (tj *TaskJob) TryEnqueue(ctx context.Context, t task.Task) (bool, error) {
	if !tj.acquireTask(t) {
		return false, nil
	}
	select {
	case tj.enqueueCh <- t:
		telemetry.Metric("hostlink.task_runner.queue.depth", len(tj.enqueueCh), map[string]any{
			"task_id":              t.ID,
			"execution_attempt_id": t.ExecutionAttemptID,
		})
		return true, nil
	case <-ctx.Done():
		tj.releaseTask(t.ID)
		return false, ctx.Err()
	}
}

// processTaskSafe runs a task the caller (Enqueue or the poll loop) reserved and recovers a
// panic in it. The reservation is released after that, so a panicked attempt stays listed until
// its local record is finalized (selfhost #7740), and the result channel's claim on a delivered
// attempt last (selfhost #7814).
func (tj *TaskJob) processTaskSafe(ctx context.Context, t task.Task, tr taskreporter.TaskReporter, channel ResultChannel) {
	defer releaseQueuedRun(t, channel)
	defer tj.releaseTask(t.ID)
	defer tj.recoverPanickedRun(ctx, t, tr, channel)
	tj.runTask(ctx, t, tr, channel)
}

// runTask executes a task's command and reports the result. It assumes the
// caller already owns the task ID's reservation (or doesn't need one).
func (tj *TaskJob) runTask(ctx context.Context, t task.Task, tr taskreporter.TaskReporter, channel ResultChannel) {
	detached := false
	useChannel := channel != nil && t.ExecutionAttemptID != ""
	spool, files := tj.openSpool(t, !useChannel)
	scriptDir, exitPath := "", os.DevNull
	if spool != nil {
		scriptDir, exitPath = spool.Dir(), spool.ExitPath()
		defer func() {
			if !detached {
				_ = spool.Remove()
			}
		}()
		defer files.Close()
	}
	tempFile, err := os.CreateTemp(scriptDir, "*_script.sh")
	if err != nil {
		t.Error = fmt.Sprintf("failed to create temp file: %v", err)
		t.Status = "failed"
		if reportErr := tr.Report(t.ID, &taskreporter.TaskResult{
			Status:   t.Status,
			Output:   t.Output,
			Error:    t.Error,
			ExitCode: t.ExitCode,
		}); reportErr != nil {
			log.Errorf("failed to report task %s: %v", t.ID, reportErr)
		}
		return
	}
	defer func() {
		if !detached {
			os.Remove(tempFile.Name())
		}
	}()

	if _, err := tempFile.WriteString(t.Command); err != nil {
		tempFile.Close()
		t.Error = fmt.Sprintf("failed to write script: %v", err)
		t.Status = "failed"
		if reportErr := tr.Report(t.ID, &taskreporter.TaskResult{
			Status:   t.Status,
			Output:   t.Output,
			Error:    t.Error,
			ExitCode: t.ExitCode,
		}); reportErr != nil {
			log.Errorf("failed to report task %s: %v", t.ID, reportErr)
		}
		return
	}
	tempFile.Close()

	if err := os.Chmod(tempFile.Name(), 0o700); err != nil {
		t.Error = fmt.Sprintf("failed to chmod: %v", err)
		t.Status = "failed"
		if reportErr := tr.Report(t.ID, &taskreporter.TaskResult{
			Status:   t.Status,
			Output:   t.Output,
			Error:    t.Error,
			ExitCode: t.ExitCode,
		}); reportErr != nil {
			log.Errorf("failed to report task %s: %v", t.ID, reportErr)
		}
		return
	}
	execCmd := buildTaskCmd(tempFile.Name(), exitPath)
	execCmd.Env = os.Environ()
	if t.SealedEnv != "" {
		env, err := tj.config.SealedEnvOpener(t.SealedEnv, t.ID)
		if err != nil {
			t.Error = fmt.Sprintf("failed to open the task's sealed env: %v", err)
			t.Status = "failed"
			if reportErr := tr.Report(t.ID, &taskreporter.TaskResult{
				Status:   t.Status,
				Output:   t.Output,
				Error:    t.Error,
				ExitCode: t.ExitCode,
			}); reportErr != nil {
				log.Errorf("failed to report task %s: %v", t.ID, reportErr)
			}
			return
		}
		execCmd.Env = append(execCmd.Env, crypto.SealedEnvAsEnviron(env)...)
	}
	// Last, so they win over any same-named entry: an agent that restarts finds the run by them.
	execCmd.Env = append(execCmd.Env, task.MarkerEnv(t.ID, t.ExecutionAttemptID, os.Getpid())...)
	if useChannel {
		detached = tj.processTaskWithResultChannel(ctx, t, execCmd, spool, files, tr, channel)
		return
	}
	detached = tj.processTaskOverHTTP(ctx, t, execCmd, spool, files, tr)
}

func (tj *TaskJob) processTaskOverHTTP(ctx context.Context, t task.Task, execCmd *exec.Cmd, spool *taskoutput.Spool, files taskoutput.Files, tr taskreporter.TaskReporter) bool {
	var combined *taskoutput.Capped
	if spool != nil {
		execCmd.Stdout, execCmd.Stderr = files.Stdout, files.Stderr
	} else {
		combined = taskoutput.NewCapped(taskoutput.MaxFieldBytes)
		execCmd.Stdout, execCmd.Stderr = combined, combined
	}
	run := newTaskRun(execCmd)
	err := run.start()
	files.Close()
	if err == nil {
		if spool != nil {
			run.watch()
			if run.detachedBy(ctx) {
				return true
			}
		}
		err = run.wait()
	}
	exitCode := 0
	errMsg := ""
	if err != nil {
		if exitError, ok := err.(*exec.ExitError); ok {
			exitCode = exitError.ExitCode()
		}
		errMsg = err.Error()
	}
	var output string
	if spool != nil {
		output, _ = taskoutput.ReadCapped(spool.CombinedPath(), taskoutput.MaxFieldBytes)
	} else {
		output = combined.String()
	}
	tj.reportHTTPResult(t, tr, "completed", output, errMsg, exitCode)
	return false
}

func (tj *TaskJob) processTaskWithResultChannel(ctx context.Context, t task.Task, execCmd *exec.Cmd, spool *taskoutput.Spool, files taskoutput.Files, tr taskreporter.TaskReporter, channel ResultChannel) bool {
	run := newTaskRun(execCmd)
	streams, err := openStreams(execCmd, spool, files, run)
	if err != nil {
		tj.reportHTTPResult(t, tr, "failed", "", err.Error(), 1)
		return false
	}
	defer streams.close()

	recorded, err := recordStart(ctx, t, channel)
	if errors.Is(err, localtaskstore.ErrStaleAttempt) {
		log.Infof("task %s not run: the server discarded execution attempt %s while it was queued", t.ID, t.ExecutionAttemptID)
		return false
	}
	if err != nil {
		tj.reportHTTPResult(t, tr, "failed", "", fmt.Sprintf("failed to record task start: %v", err), 1)
		return false
	}
	err = run.start()
	files.Close()
	if err != nil {
		tj.endUnlaunchedRun(ctx, t, recorded, err.Error(), tr, channel)
		return false
	}
	if spool != nil {
		run.watch()
	}
	detached := false
	// A panic before the script is waited on must not leave it running once the attempt is
	// finalized as interrupted (selfhost #7740).
	defer func() {
		if !detached {
			run.killUnlessExited()
		}
	}()
	if err := channel.SendStarted(ctx, localtaskstore.TaskReceipt{TaskID: t.ID, ExecutionAttemptID: t.ExecutionAttemptID}); err != nil {
		killTaskProcess(execCmd)
		tj.reportHTTPResult(t, tr, "failed", "", fmt.Sprintf("failed to report task start: %v", err), 1)
		return false
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		tj.captureStream(ctx, t, "stdout", streams.stdout, streams.stdoutSink, channel)
	}()
	go func() {
		defer wg.Done()
		tj.captureStream(ctx, t, "stderr", streams.stderr, streams.stderrSink, channel)
	}()
	wg.Wait()
	if spool != nil && ctx.Err() != nil && !isClosed(run.exited) {
		detached = true
		return true
	}

	exitCode := 0
	status := "completed"
	errMsg := ""
	err = run.wait()
	if err != nil {
		if exitError, ok := err.(*exec.ExitError); ok {
			exitCode = exitError.ExitCode()
		} else {
			exitCode = 1
		}
		status = "failed"
		errMsg = err.Error()
	}

	output, stderrText := streams.collect()
	if stderrText != "" {
		errMsg = stderrText
	}
	resultPayload := taskreporter.TaskResult{Status: status, Output: output, Error: errMsg, ExitCode: exitCode}
	finalPayload, err := json.Marshal(resultPayload)
	if err != nil {
		tj.reportHTTPResult(t, tr, status, output, errMsg, exitCode)
		return false
	}

	final := localtaskstore.FinalResult{
		MessageID:          messageID(t.ID, t.ExecutionAttemptID, "final", 0),
		TaskID:             t.ID,
		ExecutionAttemptID: t.ExecutionAttemptID,
		Status:             status,
		ExitCode:           exitCode,
		Payload:            string(finalPayload),
	}
	if err := channel.SendFinal(ctx, final); err != nil {
		tj.reportHTTPResult(t, tr, status, output, errMsg, exitCode)
	}
	return false
}

func (tj *TaskJob) captureStream(ctx context.Context, t task.Task, stream string, reader io.Reader, sink io.StringWriter, channel ResultChannel) {
	sequence := int64(1)
	chunks := make(chan string, 1)
	go func() {
		defer close(chunks)
		buffered := bufio.NewReaderSize(reader, tj.config.OutputFlushThreshold)
		for {
			buf := make([]byte, max(tj.config.OutputFlushThreshold, 1))
			n, err := buffered.Read(buf)
			if n > 0 {
				chunks <- string(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	var pending bytes.Buffer
	ticker := time.NewTicker(tj.config.OutputFlushInterval)
	defer ticker.Stop()

	flush := func() bool {
		if pending.Len() == 0 {
			return true
		}
		chunk := pending.String()
		err := channel.SendOutput(ctx, localtaskstore.OutputChunk{
			MessageID:          messageID(t.ID, t.ExecutionAttemptID, stream, sequence),
			TaskID:             t.ID,
			ExecutionAttemptID: t.ExecutionAttemptID,
			Stream:             stream,
			Sequence:           sequence,
			Payload:            chunk,
			ByteCount:          int64(len(chunk)),
		})
		if err != nil {
			return false
		}
		pending.Reset()
		sequence++
		return true
	}

	for {
		select {
		case chunk, ok := <-chunks:
			if !ok {
				flush()
				return
			}
			sink.WriteString(chunk)
			pending.WriteString(chunk)
			if pending.Len() > taskoutput.MaxFieldBytes {
				kept := append([]byte(nil), pending.Bytes()[pending.Len()-taskoutput.MaxFieldBytes/2:]...)
				pending.Reset()
				pending.Write(kept)
			}
			if pending.Len() >= tj.config.OutputFlushThreshold {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-ctx.Done():
			return
		}
	}
}

func (tj *TaskJob) reportHTTPResult(t task.Task, tr taskreporter.TaskReporter, status, output, errMsg string, exitCode int) {
	if reportErr := tr.Report(t.ID, &taskreporter.TaskResult{
		Status:   status,
		Output:   output,
		Error:    errMsg,
		ExitCode: exitCode,
	}); reportErr != nil {
		log.Errorf("failed to report task %s: %v", t.ID, reportErr)
	}
}

func messageID(taskID, attemptID, stream string, sequence int64) string {
	parts := []string{"msg", taskID, attemptID, stream, fmt.Sprintf("%d", sequence), fmt.Sprintf("%d", time.Now().UnixNano())}
	return strings.NewReplacer("/", "-", " ", "-", "|", "-").Replace(strings.Join(parts, "-"))
}

func (tj *TaskJob) Shutdown() {
	if tj.cancel != nil {
		tj.cancel()
	}
	tj.wg.Wait()
}

// defaultSealedEnvOpener opens a sealed env with the agent's own private key.
func defaultSealedEnvOpener(sealed, taskID string) (map[string]string, error) {
	privateKey, err := crypto.LoadPrivateKey(appconf.AgentPrivateKeyPath())
	if err != nil {
		return nil, fmt.Errorf("agent key: %w", err)
	}
	return crypto.OpenSealedEnv(sealed, taskID, privateKey)
}
