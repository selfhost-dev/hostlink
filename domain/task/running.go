package task

import "sort"

// RunningAttempt names a task attempt the agent's task runner holds, queued or running. The
// control plane renews the lease of each attempt an agent reports (selfhost #7625, #7740).
type RunningAttempt struct {
	TaskID             string `json:"task_id"`
	ExecutionAttemptID string `json:"execution_attempt_id"`
}

// ReportableAttempts returns the attempts the control plane can match, the ones with both a
// task ID and an execution attempt ID, and whether every attempt had both.
func ReportableAttempts(attempts []RunningAttempt) ([]RunningAttempt, bool) {
	reportable := make([]RunningAttempt, 0, len(attempts))
	complete := true
	for _, attempt := range attempts {
		if attempt.TaskID == "" || attempt.ExecutionAttemptID == "" {
			complete = false
			continue
		}
		reportable = append(reportable, attempt)
	}
	return reportable, complete
}

// MaxReportedAttempts is the most attempts a heartbeat reports; the server reads a longer list
// as no report (selfhost #7625).
const MaxReportedAttempts = 33

// MergeAttempts returns primary plus each attempt of extra whose task primary does not name,
// ordered by task ID. A task is named once, with primary's attempt.
func MergeAttempts(primary, extra []RunningAttempt) []RunningAttempt {
	named := make(map[string]struct{}, len(primary)+len(extra))
	merged := make([]RunningAttempt, 0, len(primary)+len(extra))
	for _, list := range [][]RunningAttempt{primary, extra} {
		for _, attempt := range list {
			if _, ok := named[attempt.TaskID]; ok {
				continue
			}
			named[attempt.TaskID] = struct{}{}
			merged = append(merged, attempt)
		}
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].TaskID < merged[j].TaskID })
	return merged
}

// UnionAttempts returns every distinct (task, attempt) pair of the lists, ordered by task ID
// then attempt ID. Unlike MergeAttempts, a task can be named with more than one attempt.
func UnionAttempts(lists ...[]RunningAttempt) []RunningAttempt {
	seen := make(map[RunningAttempt]struct{})
	union := make([]RunningAttempt, 0)
	for _, list := range lists {
		for _, attempt := range list {
			if _, ok := seen[attempt]; ok {
				continue
			}
			seen[attempt] = struct{}{}
			union = append(union, attempt)
		}
	}
	sort.Slice(union, func(i, j int) bool {
		if union[i].TaskID != union[j].TaskID {
			return union[i].TaskID < union[j].TaskID
		}
		return union[i].ExecutionAttemptID < union[j].ExecutionAttemptID
	})
	return union
}
