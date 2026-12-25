package taskrecovery

import (
	"context"
	"log"
	"time"

	"hostlink/app/jobs/taskjob"
	"hostlink/app/services/localtaskstore"
	"hostlink/domain/task"
)

// RecordStore is the local task store as recovery uses it.
type RecordStore interface {
	TaskState(taskID, executionAttemptID string) (localtaskstore.TaskState, error)
	RecordStarted(taskID, executionAttemptID string) error
	MarkInterruptedRunningTasksExcept(keep []task.RunningAttempt) error
}

// Options bound how long recovery waits.
type Options struct {
	// KillTimeout is how long to wait for killed runs to disappear.
	KillTimeout time.Duration
	// PollInterval is how often a killed or adopted run is checked.
	PollInterval time.Duration
}

func (o Options) withDefaults() Options {
	if o.KillTimeout == 0 {
		o.KillTimeout = 10 * time.Second
	}
	if o.PollInterval == 0 {
		o.PollInterval = 100 * time.Millisecond
	}
	return o
}

// Result is what startup recovery found and did.
type Result struct {
	// Adopted are runs matched to a received or running record: left running, to be listed and
	// watched by the task runner (taskjob.Adopt).
	Adopted []Leftover
	// Unresolved are processes of killed runs still alive after KillTimeout.
	Unresolved []Process
	// ScanErr is why /proc could not be listed, if it could not.
	ScanErr error

	finder *Finder
	opts   Options
}

// Recover runs before the agent first reports and before it starts a task. It finds the runs a
// previous agent process left running; adopts each that matches a received or running record
// (the record stays running, a received one becomes running); kills each other run it can tell
// is a task (a marked run whose leader is a task script, or an older agent's unmarked task
// script) and waits for it to disappear; and only then ends the remaining running records as
// interrupted, so no record of a live run is finalized. A marked run that matches no record and
// whose leader is not a task script (a daemon a task started, or a script that exec'd another
// program) is left alone. If /proc cannot be listed, the running records are ended as before
// and SnapshotGate withholds the complete-snapshot claim. store may be nil (no local store):
// nothing is adopted. The error is the store's.
func Recover(store RecordStore, finder *Finder, opts Options) (Result, error) {
	result := Result{finder: finder, opts: opts.withDefaults()}
	leftovers, err := finder.Find()
	if err != nil {
		result.ScanErr = err
		log.Printf("task recovery: leftover task processes not listed (%v); running records are ended as interrupted and the hello is not a complete snapshot", err)
		if store == nil {
			return result, nil
		}
		return result, store.MarkInterruptedRunningTasksExcept(nil)
	}

	var keep []task.RunningAttempt
	adopted := make(map[task.RunningAttempt]bool)
	var killed []Process
	for _, leftover := range preferScriptLeaders(leftovers) {
		attempt := task.RunningAttempt{TaskID: leftover.TaskID, ExecutionAttemptID: leftover.AttemptID}
		if adopted[attempt] {
			continue
		}
		if leftover.Marked && claimLiveRecord(store, attempt) {
			adopted[attempt] = true
			keep = append(keep, attempt)
			result.Adopted = append(result.Adopted, leftover)
			log.Printf("task recovery: adopting task %s (execution_attempt_id=%s, pid %d) left running by the previous agent process", leftover.TaskID, leftover.AttemptID, leftover.Leader.PID)
			continue
		}
		if leftover.Marked && !leftover.Leader.Script {
			log.Printf("task recovery: leaving pid %d alone: it carries task %s's markers but is not a task script and matches no running record", leftover.Leader.PID, leftover.TaskID)
			continue
		}
		log.Printf("task recovery: killing pid %d (task %q, execution_attempt_id %q): a run of the previous agent process with no running record", leftover.Leader.PID, leftover.TaskID, leftover.AttemptID)
		finder.KillLeftover(leftover)
		killed = append(killed, leftover.Members...)
	}
	result.Unresolved = finder.WaitGone(killed, result.opts.KillTimeout, result.opts.PollInterval)
	for _, p := range result.Unresolved {
		log.Printf("task recovery: pid %d is still alive after SIGKILL; the hello is not a complete snapshot while it lives", p.PID)
	}

	if store == nil {
		return result, nil
	}
	return result, store.MarkInterruptedRunningTasksExcept(keep)
}

// SnapshotGate returns why the hello must not claim a complete task snapshot ("" when it may):
// /proc could not be listed, or a killed run is still alive.
func (r Result) SnapshotGate() func() string {
	return func() string {
		if r.ScanErr != nil {
			return "leftover_scan_failed"
		}
		for _, p := range r.Unresolved {
			if r.finder.Alive(p) {
				return "leftover_task_alive"
			}
		}
		return ""
	}
}

// AdoptedRuns are the adopted runs for the task runner, each waiting for its leader to exit.
func (r Result) AdoptedRuns() []taskjob.AdoptedRun {
	runs := make([]taskjob.AdoptedRun, 0, len(r.Adopted))
	for _, leftover := range r.Adopted {
		leader := leftover.Leader
		runs = append(runs, taskjob.AdoptedRun{
			TaskID:             leftover.TaskID,
			ExecutionAttemptID: leftover.AttemptID,
			Wait: func(ctx context.Context) error {
				return r.finder.waitExit(ctx, leader, r.opts.PollInterval*10)
			},
		})
	}
	return runs
}

func (f *Finder) waitExit(ctx context.Context, p Process, poll time.Duration) error {
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for f.Alive(p) {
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

// preferScriptLeaders orders marked runs of one attempt with the task script's group first, so
// that is the one adopted.
func preferScriptLeaders(leftovers []Leftover) []Leftover {
	ordered := make([]Leftover, 0, len(leftovers))
	for _, l := range leftovers {
		if l.Leader.Script {
			ordered = append(ordered, l)
		}
	}
	for _, l := range leftovers {
		if !l.Leader.Script {
			ordered = append(ordered, l)
		}
	}
	return ordered
}
