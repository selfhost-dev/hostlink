package taskrecovery

import (
	"sync"
	"time"
)

// runLiveness decides whether a leftover run is still running the way the runner decides it for
// a normal run: the run lasts while a process holds the stdout or stderr pipe the previous agent
// read its output from (the runner reads them to EOF), so a background child whose output is
// redirected does not keep it alive. If the leader's output was not a pipe when found, the run
// lasts while its leader lives, then at most grace longer while its other processes live
// (selfhost #7778).
type runLiveness struct {
	finder *Finder
	run    Leftover
	grace  time.Duration

	mu           sync.Mutex
	leaderGoneAt time.Time
}

func newRunLiveness(finder *Finder, run Leftover, grace time.Duration) *runLiveness {
	return &runLiveness{finder: finder, run: run, grace: grace}
}

func (v *runLiveness) alive() bool {
	procs, err := v.finder.procs()
	if err != nil {
		return v.finder.Alive(v.run.Leader)
	}
	var mine []Process
	for _, p := range procs {
		if v.belongs(p) {
			mine = append(mine, p)
		}
	}
	if len(v.run.Pipes) > 0 {
		for _, p := range mine {
			for _, pipe := range v.run.Pipes {
				if p.Pipes[pipe] {
					return true
				}
			}
		}
		return false
	}
	for _, p := range mine {
		if p.PID == v.run.Leader.PID && p.StartTime == v.run.Leader.StartTime {
			return true
		}
	}
	v.mu.Lock()
	if v.leaderGoneAt.IsZero() {
		v.leaderGoneAt = time.Now()
	}
	inGrace := time.Since(v.leaderGoneAt) < v.grace
	v.mu.Unlock()
	return inGrace && len(mine) > 0
}

// belongs reports whether p may be one of the run's processes: it carries the run's markers, or,
// for an older agent's unmarked run, it is an unmarked process in a task scope.
func (v *runLiveness) belongs(p Process) bool {
	if v.run.Marked {
		return p.Marked && p.TaskID == v.run.TaskID && p.AttemptID == v.run.AttemptID
	}
	return !p.Marked && p.InTaskScope
}
