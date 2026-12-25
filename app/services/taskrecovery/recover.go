package taskrecovery

import (
	"context"
	"log"
	"slices"
	"time"

	"hostlink/app/jobs/taskjob"
	"hostlink/app/services/localtaskstore"
	"hostlink/app/services/taskoutput"
	"hostlink/domain/task"
)

// RecordStore is the local task store as recovery uses it.
type RecordStore interface {
	Snapshot() (localtaskstore.Snapshot, error)
	TaskState(taskID, executionAttemptID string) (localtaskstore.TaskState, error)
	RecordStarted(taskID, executionAttemptID string) error
	MarkInterruptedRunningTasksExcept(keep []task.RunningAttempt) error
}

// Options tune recovery.
type Options struct {
	// PollInterval is how often a leftover run is checked for exit.
	PollInterval time.Duration
	// LeaderGrace is how long a run whose output was not a pipe lasts after its leader exited
	// while its other processes live.
	LeaderGrace time.Duration
	OutputDir   string
}

func (o Options) withDefaults() Options {
	if o.PollInterval == 0 {
		o.PollInterval = time.Second
	}
	if o.LeaderGrace == 0 {
		o.LeaderGrace = time.Minute
	}
	return o
}

// Adoption is a marked run the agent adopts.
type Adoption struct {
	Leftover
	// Matched: the attempt had a received or running record. A run adopted by its markers alone
	// (no record, or an ended one) withholds the complete-snapshot claim while it lives.
	Matched bool

	live *runLiveness
}

// Result is what startup recovery found and did.
type Result struct {
	// Adopted are the marked runs, listed and watched by the task runner (taskjob.Adopt).
	Adopted []Adoption
	// Unmatched are unmarked runs of an agent older than the markers. They are left running but
	// cannot be listed: while one lives, the hello claims no complete snapshot and heartbeats
	// carry no running_tasks (the server renews every lease the agent holds, as before).
	Unmatched []Leftover
	// Deferred are running records not ended because an unmatched run lives: any of them may be
	// its record. They are adopted until the unmatched runs have exited.
	Deferred []task.RunningAttempt
	Ended    []task.RunningAttempt
	// ScanErr is why /proc could not be listed, if it could not. It holds for the whole agent
	// process: both gates stay closed until the agent restarts.
	ScanErr error

	finder        *Finder
	opts          Options
	unmatchedLive []*runLiveness
	// endAllAfterOldRuns: the running records could not be read while unmatched runs lived, so
	// EndRecordsAfterOldRuns ends them once those runs have exited.
	endAllAfterOldRuns bool
	store              RecordStore
	adoptedAttempts    []task.RunningAttempt
}

// Recover runs before the agent first reports and before it starts a task. It never kills a
// run. It finds the runs a previous agent process left running and:
//   - adopts every marked run, by its markers: the record stays running (a received one becomes
//     running); with no record, a running record is created when the store can write one;
//   - leaves every unmarked run (an older agent's) running, unlisted, and keeps the running
//     records unended while one lives;
//   - only then ends the remaining running records as interrupted, so no record of a live run
//     is ended.
//
// If /proc cannot be listed, the running records are ended as before, except those whose task
// output spool holds an exit code, and the gates withhold the complete-snapshot claim and the
// heartbeat report. Every spool no adopted run or kept record needs is removed. store may be nil (no local store). The
// error is the store's.
func Recover(store RecordStore, finder *Finder, opts Options) (Result, error) {
	result := Result{finder: finder, opts: opts.withDefaults(), store: store}
	leftovers, err := finder.Find()
	if err != nil {
		result.ScanErr = err
		log.Printf("task recovery: leftover task runs not listed (%v); running records are ended as interrupted, and neither the hello nor the heartbeat reports a complete list", err)
		if store == nil {
			result.removeUnneededSpools()
			return result, nil
		}
		result.adoptEndedRuns(store, nil)
		if err := store.MarkInterruptedRunningTasksExcept(result.Ended); err != nil {
			return result, err
		}
		result.removeUnneededSpools()
		return result, nil
	}

	var keep []task.RunningAttempt
	seen := make(map[task.RunningAttempt]bool)
	for _, leftover := range leftovers {
		if !leftover.Marked {
			result.Unmatched = append(result.Unmatched, leftover)
			result.unmatchedLive = append(result.unmatchedLive, newRunLiveness(finder, leftover, result.opts.LeaderGrace))
			log.Printf("task recovery: pid %d is a task run of an older agent (no markers); it is left running, and while it lives the hello claims no complete snapshot and heartbeats carry no running_tasks", leftover.Leader.PID)
			continue
		}
		attempt := task.RunningAttempt{TaskID: leftover.TaskID, ExecutionAttemptID: leftover.AttemptID}
		if seen[attempt] {
			continue
		}
		seen[attempt] = true
		matched := claimLiveRecord(store, attempt)
		if matched || recordByMarkers(store, attempt) {
			keep = append(keep, attempt)
		}
		result.Adopted = append(result.Adopted, Adoption{Leftover: leftover, Matched: matched, live: newRunLiveness(finder, leftover, result.opts.LeaderGrace)})
		result.adoptedAttempts = append(result.adoptedAttempts, attempt)
		log.Printf("task recovery: adopting task %s (execution_attempt_id=%s, pid %d, record matched: %t) left running by the previous agent process", leftover.TaskID, leftover.AttemptID, leftover.Leader.PID, matched)
	}

	if store == nil {
		result.removeUnneededSpools()
		return result, nil
	}
	result.adoptEndedRuns(store, keep)
	keep = append(keep, result.Ended...)
	if len(result.Unmatched) > 0 {
		deferred, err := runningRecordsExcept(store, keep)
		result.Deferred = deferred
		result.endAllAfterOldRuns = err != nil
		result.removeUnneededSpools()
		return result, nil
	}
	if err := store.MarkInterruptedRunningTasksExcept(keep); err != nil {
		return result, err
	}
	result.removeUnneededSpools()
	return result, nil
}

func (r Result) removeUnneededSpools() {
	if r.opts.OutputDir == "" {
		return
	}
	var keep []taskoutput.Spool
	for _, attempt := range slices.Concat(r.adoptedAttempts, r.Ended, r.Deferred) {
		keep = append(keep, taskoutput.New(r.opts.OutputDir, attempt.TaskID, attempt.ExecutionAttemptID))
	}
	if err := taskoutput.RemoveAllExcept(r.opts.OutputDir, keep); err != nil {
		log.Printf("task recovery: task output spools not removed: %v", err)
	}
}

// adoptEndedRuns finds the records, running or received, whose run ended while no agent ran: its
// spool holds an exit code. A received record is one whose run was launched by a previous agent
// process that stopped before it recorded the start; it is recorded as started, so its spooled
// result is reported and a redelivery never runs it again (selfhost #7814).
func (r *Result) adoptEndedRuns(store RecordStore, keep []task.RunningAttempt) {
	if r.opts.OutputDir == "" {
		return
	}
	seen := make(map[task.RunningAttempt]bool, len(keep))
	for _, attempt := range keep {
		seen[attempt] = true
	}
	snapshot, err := store.Snapshot()
	if err != nil {
		log.Printf("task recovery: running records not read (%v); no spooled result of a run that ended while no agent ran is reported", err)
		return
	}
	for _, state := range snapshot.Tasks {
		attempt := task.RunningAttempt{TaskID: state.TaskID, ExecutionAttemptID: state.ExecutionAttemptID}
		unended := state.Status == localtaskstore.TaskStatusRunning || state.Status == localtaskstore.TaskStatusReceived
		if !unended || seen[attempt] {
			continue
		}
		seen[attempt] = true
		if _, ok := taskoutput.New(r.opts.OutputDir, attempt.TaskID, attempt.ExecutionAttemptID).ExitCode(); !ok {
			continue
		}
		if state.Status == localtaskstore.TaskStatusReceived {
			if err := store.RecordStarted(attempt.TaskID, attempt.ExecutionAttemptID); err != nil {
				log.Printf("task recovery: ERROR task %s (execution_attempt_id=%s) not recorded as started: %v; if its spooled result is not delivered, a redelivery runs it again", attempt.TaskID, attempt.ExecutionAttemptID, err)
			}
		}
		r.Ended = append(r.Ended, attempt)
		log.Printf("task recovery: task %s (execution_attempt_id=%s) ended while no agent ran; its spooled result is reported", attempt.TaskID, attempt.ExecutionAttemptID)
	}
}

// SnapshotGate returns why the hello must not claim a complete task snapshot ("" when it may):
// /proc could not be listed, an unmatched run lives, or a run adopted by its markers alone
// lives.
func (r Result) SnapshotGate() func() string {
	reportGate := r.ReportGate()
	return func() string {
		if reason := reportGate(); reason != "" {
			return reason
		}
		for _, adoption := range r.Adopted {
			if !adoption.Matched && adoption.live.alive() {
				return "leftover_task_alive"
			}
		}
		return ""
	}
}

// ReportGate returns why heartbeats must carry no running_tasks ("" when they may): /proc could
// not be listed, or an unmatched run, which no report can name, lives. Without a report the
// server renews every lease the agent holds, so the run's task is neither released nor expired.
func (r Result) ReportGate() func() string {
	return func() string {
		if r.ScanErr != nil {
			return "leftover_scan_failed"
		}
		if r.unmatchedAlive() {
			return "leftover_task_alive"
		}
		return ""
	}
}

// AdoptedRuns are the runs for the task runner: each adopted run waits until it ends as a normal
// run would (runLiveness), each deferred record until the unmatched runs have ended.
func (r Result) AdoptedRuns() []taskjob.AdoptedRun {
	runs := make([]taskjob.AdoptedRun, 0, len(r.Adopted)+len(r.Deferred)+len(r.Ended))
	for _, attempt := range r.Ended {
		runs = append(runs, taskjob.AdoptedRun{
			TaskID:             attempt.TaskID,
			ExecutionAttemptID: attempt.ExecutionAttemptID,
			Wait:               func(context.Context) error { return nil },
		})
	}
	for _, adoption := range r.Adopted {
		live := adoption.live
		runs = append(runs, taskjob.AdoptedRun{
			TaskID:             adoption.TaskID,
			ExecutionAttemptID: adoption.AttemptID,
			Wait: func(ctx context.Context) error {
				return r.waitUntil(ctx, func() bool { return !live.alive() })
			},
		})
	}
	for _, attempt := range r.Deferred {
		runs = append(runs, taskjob.AdoptedRun{
			TaskID:             attempt.TaskID,
			ExecutionAttemptID: attempt.ExecutionAttemptID,
			Wait: func(ctx context.Context) error {
				return r.waitUntil(ctx, func() bool { return !r.unmatchedAlive() })
			},
		})
	}
	return runs
}

func (r Result) unmatchedAlive() bool {
	for _, live := range r.unmatchedLive {
		if live.alive() {
			return true
		}
	}
	return false
}

// EndRecordsAfterOldRuns covers a store whose running records could not be read while an older
// agent's runs lived (so none was deferred by name): once those runs have ended, it ends every
// running record but the adopted runs still alive, as startup would have. It returns at once
// otherwise; run it in its own goroutine.
func (r Result) EndRecordsAfterOldRuns(ctx context.Context) {
	if !r.endAllAfterOldRuns || r.store == nil {
		return
	}
	if err := r.waitUntil(ctx, func() bool { return !r.unmatchedAlive() }); err != nil {
		return
	}
	var keep []task.RunningAttempt
	for i, adoption := range r.Adopted {
		if adoption.live.alive() {
			keep = append(keep, r.adoptedAttempts[i])
		}
	}
	if err := r.store.MarkInterruptedRunningTasksExcept(keep); err != nil {
		log.Printf("task recovery: running records not ended after the older agent's runs: %v", err)
	}
}

func (r Result) waitUntil(ctx context.Context, done func() bool) error {
	ticker := time.NewTicker(r.opts.PollInterval)
	defer ticker.Stop()
	for !done() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

// claimLiveRecord reports whether the attempt has a received or running record, recording a
// received one as started (its process is running).
func claimLiveRecord(store RecordStore, attempt task.RunningAttempt) bool {
	if store == nil || attempt.TaskID == "" || attempt.ExecutionAttemptID == "" {
		return false
	}
	state, err := store.TaskState(attempt.TaskID, attempt.ExecutionAttemptID)
	if err != nil || !state.Exists || state.ExecutionAttemptID != attempt.ExecutionAttemptID {
		return false
	}
	switch state.Status {
	case localtaskstore.TaskStatusRunning:
		return true
	case localtaskstore.TaskStatusReceived:
		if err := store.RecordStarted(attempt.TaskID, attempt.ExecutionAttemptID); err != nil {
			log.Printf("task recovery: task %s (execution_attempt_id=%s) not recorded as started: %v", attempt.TaskID, attempt.ExecutionAttemptID, err)
		}
		return true
	}
	return false
}

// recordByMarkers creates a running record for a run with no record at all (a wiped store, or
// local delivery off), so its final can go through the store; it reports whether it did. A
// record that says the attempt ended is left as it is.
func recordByMarkers(store RecordStore, attempt task.RunningAttempt) bool {
	if store == nil || attempt.TaskID == "" || attempt.ExecutionAttemptID == "" {
		return false
	}
	state, err := store.TaskState(attempt.TaskID, attempt.ExecutionAttemptID)
	if err != nil || state.Exists {
		return false
	}
	if err := store.RecordStarted(attempt.TaskID, attempt.ExecutionAttemptID); err != nil {
		log.Printf("task recovery: no record created for adopted task %s (execution_attempt_id=%s): %v", attempt.TaskID, attempt.ExecutionAttemptID, err)
		return false
	}
	return true
}

func runningRecordsExcept(store RecordStore, keep []task.RunningAttempt) ([]task.RunningAttempt, error) {
	kept := make(map[task.RunningAttempt]bool, len(keep))
	for _, attempt := range keep {
		kept[attempt] = true
	}
	snapshot, err := store.Snapshot()
	if err != nil {
		log.Printf("task recovery: running records not read (%v); none is ended until the older agent's runs have exited", err)
		return nil, err
	}
	var deferred []task.RunningAttempt
	for _, state := range snapshot.Tasks {
		attempt := task.RunningAttempt{TaskID: state.TaskID, ExecutionAttemptID: state.ExecutionAttemptID}
		if state.Status == localtaskstore.TaskStatusRunning && !kept[attempt] {
			deferred = append(deferred, attempt)
		}
	}
	if len(deferred) > 0 {
		log.Printf("task recovery: %d running record(s) are kept running until the older agent's runs have exited", len(deferred))
	}
	return deferred, nil
}
