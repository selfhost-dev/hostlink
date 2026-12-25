package heartbeat

import (
	"fmt"

	"hostlink/domain/task"

	"github.com/labstack/gommon/log"
)

// RunningTaskLister is the task runner: it lists every attempt it holds,
// queued or running, poll-loop runs included.
type RunningTaskLister interface {
	RunningTasks() []task.RunningAttempt
}

// UnackedFinalLister is the local task store: it lists the attempts whose
// final waits in the outbox for the server's acknowledgement.
type UnackedFinalLister interface {
	UnackedFinalAttempts() ([]task.RunningAttempt, error)
}

type Option func(*heartbeatService)

// WithRunningTasks makes every heartbeat report the attempts the task runner
// holds, so the server renews only their leases and lets a task the agent no
// longer runs expire (selfhost #7740).
func WithRunningTasks(lister RunningTaskLister) Option {
	return func(s *heartbeatService) { s.running = lister }
}

// WithUnackedFinals adds the attempts whose final the server has not yet
// acknowledged to the report. Their run has ended, but until the final is
// delivered (the WebSocket replays it on reconnect) the server still holds the
// task in_progress, and letting its lease lapse would requeue a task that
// finished.
func WithUnackedFinals(lister UnackedFinalLister) Option {
	return func(s *heartbeatService) { s.unackedFinals = lister }
}

// WithReportGate makes a heartbeat carry no running_tasks while gate returns a reason: startup
// recovery found a run of a previous agent process it cannot name, or could not look
// (selfhost #7778). Without a report the server renews every lease the agent holds.
func WithReportGate(gate func() string) Option {
	return func(s *heartbeatService) { s.reportGate = gate }
}

func applyOptions(s *heartbeatService, opts []Option) *heartbeatService {
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// runningTasksReport is the running_tasks a heartbeat carries: every attempt
// the runner holds plus every attempt with an unacknowledged final, as an
// empty list when there is none. An attempt without an execution attempt ID
// cannot be matched by the server and is left out; such a run is a task the
// poll loop fetched while it was pending, and the server renews in_progress
// tasks only.
//
// It returns nil, which omits the key, when no runner is wired, when the
// unacknowledged finals cannot be read, or when the list is over
// task.MaxReportedAttempts. Omitting it makes the server renew every lease the
// agent holds, as before; cutting the list instead would let the attempts
// left out lapse and be requeued while they run or wait for their result.
func (s *heartbeatService) runningTasksReport() []task.RunningAttempt {
	if s.running == nil {
		return nil
	}
	attempts, skip := s.buildRunningTasksReport()
	s.noteReportSkip(skip)
	if skip.code != "" {
		return nil
	}
	return attempts
}

// reportSkip is why a heartbeat sends no running_tasks: a short code, compared from one beat to
// the next, and a detail for the log (the count or the error, which change from beat to beat).
type reportSkip struct {
	code   string
	detail string
}

const (
	skipFinalsUnreadable = "unacked_finals_unreadable"
	skipOverCap          = "over_report_cap"
)

func (s *heartbeatService) buildRunningTasksReport() ([]task.RunningAttempt, reportSkip) {
	if s.reportGate != nil {
		if code := s.reportGate(); code != "" {
			return nil, reportSkip{code, "a task run the previous agent process left cannot be named (" + code + ")"}
		}
	}
	attempts, _ := task.ReportableAttempts(s.running.RunningTasks())
	if s.unackedFinals != nil {
		finals, err := s.unackedFinals.UnackedFinalAttempts()
		if err != nil {
			return nil, reportSkip{skipFinalsUnreadable, fmt.Sprintf("unacknowledged finals not read (%v)", err)}
		}
		reportableFinals, _ := task.ReportableAttempts(finals)
		attempts = task.MergeAttempts(attempts, reportableFinals)
	}
	if len(attempts) > task.MaxReportedAttempts {
		return nil, reportSkip{skipOverCap, fmt.Sprintf("%d running tasks is over the report cap of %d", len(attempts), task.MaxReportedAttempts)}
	}
	return attempts, reportSkip{}
}

// noteReportSkip logs when heartbeats stop or resume carrying running_tasks, or skip it for
// another reason, not on every beat (one every few seconds). It compares the code only, so a
// changing count or error text does not log again. It reports whether it logged.
func (s *heartbeatService) noteReportSkip(skip reportSkip) bool {
	s.reportMu.Lock()
	defer s.reportMu.Unlock()
	if skip.code == s.lastReportSkip {
		return false
	}
	previous := s.lastReportSkip
	s.lastReportSkip = skip.code
	if skip.code != "" {
		log.Warnf("heartbeat: %s; sending no running_tasks, so the server renews every lease this agent holds", skip.detail)
	} else {
		log.Infof("heartbeat: running_tasks sent again (it was skipped: %s)", previous)
	}
	return true
}
