// Package taskrecovery finds the task runs a previous agent process left running, before the
// agent first reports, so it adopts them instead of reporting them interrupted or leaving them
// to be released (selfhost #7778). Tasks outlive an agent restart: they run in their own systemd
// scopes and hostlink.service uses KillMode=process. The agent never kills a leftover run.
package taskrecovery

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"hostlink/domain/task"
)

// Process is one process read from /proc.
type Process struct {
	PID       int
	PPID      int
	PGID      int
	StartTime string
	TaskID    string
	AttemptID string
	AgentPID  int
	// Marked: its environment carries the task markers (task.MarkerEnv).
	Marked bool
	// Script: one of its arguments is a task script the runner wrote (<TMPDIR>/<digits>_script.sh,
	// os.CreateTemp's name for "*_script.sh"), the shape of the shell an agent starts for a task.
	Script bool
	// InTaskScope: it runs in a hostlink-task-*.scope unit.
	InTaskScope bool
}

// Leftover is a run of a previous agent process that is still alive.
type Leftover struct {
	// Marked runs carry their task and attempt; an unmarked one (an older agent's) does not.
	Marked    bool
	TaskID    string
	AttemptID string
	// Leader is the run's own process: the shell the agent started.
	Leader Process
	// Members are the run's processes when it was found: its process group for a marked run,
	// the leader and its descendants for an unmarked one.
	Members []Process
}

// Finder reads /proc. Off Linux there is nothing to find (tasks there are the agent's children).
// It only reads: the agent never kills a leftover run.
type Finder struct {
	// ProcRoot is the proc filesystem; empty means none.
	ProcRoot string
	SelfPID  int
}

// NewFinder returns the finder for this machine.
func NewFinder() *Finder {
	root := ""
	if runtime.GOOS == "linux" {
		root = "/proc"
	}
	return &Finder{ProcRoot: root, SelfPID: os.Getpid()}
}

// Find lists the live runs of a previous agent process; call it before this agent starts a
// task. A marked run is a process group led by a task script carrying the markers (every task
// runs in its own group); a group whose leader has exited, or whose leader is not a task script
// (a daemon a task started with setsid, or a script that exec'd another program), is not a run.
// An unmarked run is an older agent's task script in a hostlink-task scope, with its
// descendants. It fails only when /proc itself cannot be listed.
func (f *Finder) Find() ([]Leftover, error) {
	if f.ProcRoot == "" {
		return nil, nil
	}
	procs, err := f.snapshot()
	if err != nil {
		return nil, err
	}
	var leftovers []Leftover
	for _, p := range procs {
		if p.PID == f.SelfPID {
			continue
		}
		switch {
		case p.Marked && p.Script && p.PID == p.PGID:
			leftover := Leftover{Marked: true, TaskID: p.TaskID, AttemptID: p.AttemptID, Leader: p}
			for _, member := range procs {
				if member.PGID == p.PGID {
					leftover.Members = append(leftover.Members, member)
				}
			}
			leftovers = append(leftovers, leftover)
		case unmarkedTaskScript(p) && !hasTaskScriptAncestor(p, procs):
			leftovers = append(leftovers, Leftover{Leader: p, Members: append([]Process{p}, descendants(p, procs)...)})
		}
	}
	return leftovers, nil
}

// Alive reports whether p is still the same live process: its start time is unchanged (no pid
// reuse) and it is not a zombie.
func (f *Finder) Alive(p Process) bool {
	current, ok := f.readProcess(p.PID)
	return ok && current.StartTime == p.StartTime
}

// groupAlive reports whether a marked run still has a process: one in its process group that
// carries its markers. It looks for members started after Find too, and a reused group id with
// other markers does not count (selfhost #7778).
func (f *Finder) groupAlive(l Leftover) bool {
	procs, err := f.snapshot()
	if err != nil {
		return f.Alive(l.Leader)
	}
	for _, p := range procs {
		if p.PGID == l.Leader.PGID && p.Marked && p.TaskID == l.TaskID && p.AttemptID == l.AttemptID {
			return true
		}
	}
	return false
}

// anyAlive reports whether any of procs is still alive.
func (f *Finder) anyAlive(procs []Process) bool {
	for _, p := range procs {
		if f.Alive(p) {
			return true
		}
	}
	return false
}

func (f *Finder) snapshot() ([]Process, error) {
	entries, err := os.ReadDir(f.ProcRoot)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", f.ProcRoot, err)
	}
	var procs []Process
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if p, ok := f.readProcess(pid); ok {
			procs = append(procs, p)
		}
	}
	return procs, nil
}

// readProcess reads one live process; false when it is gone, a zombie, or unreadable.
func (f *Finder) readProcess(pid int) (Process, bool) {
	dir := filepath.Join(f.ProcRoot, strconv.Itoa(pid))
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return Process{}, false
	}
	p, ok := parseStat(pid, stat)
	if !ok {
		return Process{}, false
	}
	if environ, err := os.ReadFile(filepath.Join(dir, "environ")); err == nil {
		applyMarkers(&p, environ)
	}
	cmdline, _ := os.ReadFile(filepath.Join(dir, "cmdline"))
	p.Script = runsTaskScript(cmdline)
	cgroup, _ := os.ReadFile(filepath.Join(dir, "cgroup"))
	p.InTaskScope = inTaskScope(cgroup)
	return p, true
}

// parseStat reads state, ppid, pgrp and starttime from /proc/<pid>/stat. The command name is in
// parentheses and may hold spaces or parentheses, so fields are counted after the last ')'.
func parseStat(pid int, stat []byte) (Process, bool) {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return Process{}, false
	}
	fields := strings.Fields(string(stat[end+1:]))
	// fields[0] is field 3 (state); starttime is field 22.
	if len(fields) < 20 || fields[0] == "Z" || fields[0] == "X" {
		return Process{}, false
	}
	ppid, err1 := strconv.Atoi(fields[1])
	pgid, err2 := strconv.Atoi(fields[2])
	if err1 != nil || err2 != nil {
		return Process{}, false
	}
	return Process{PID: pid, PPID: ppid, PGID: pgid, StartTime: fields[19]}, true
}

func applyMarkers(p *Process, environ []byte) {
	for _, entry := range bytes.Split(environ, []byte{0}) {
		key, value, ok := strings.Cut(string(entry), "=")
		if !ok {
			continue
		}
		switch key {
		case task.EnvTaskID:
			p.TaskID = value
			p.Marked = value != ""
		case task.EnvAttemptID:
			p.AttemptID = value
		case task.EnvAgentPID:
			p.AgentPID, _ = strconv.Atoi(value)
		}
	}
}

func inTaskScope(cgroup []byte) bool {
	for _, line := range strings.Split(string(cgroup), "\n") {
		path := line[strings.LastIndexByte(line, ':')+1:]
		base := filepath.Base(path)
		if strings.HasPrefix(base, "hostlink-task-") && strings.HasSuffix(base, ".scope") {
			return true
		}
	}
	return false
}

// taskScriptName is the runner's script name: os.CreateTemp("", "*_script.sh") puts digits
// where the * is.
var taskScriptName = regexp.MustCompile(`^[0-9]+_script\.sh$`)

func runsTaskScript(cmdline []byte) bool {
	for _, arg := range bytes.Split(cmdline, []byte{0}) {
		if taskScriptName.MatchString(filepath.Base(string(arg))) {
			return true
		}
	}
	return false
}

func unmarkedTaskScript(p Process) bool {
	return !p.Marked && p.Script && p.InTaskScope
}

func hasTaskScriptAncestor(p Process, procs []Process) bool {
	byPID := make(map[int]Process, len(procs))
	for _, q := range procs {
		byPID[q.PID] = q
	}
	seen := map[int]bool{p.PID: true}
	for parent, ok := byPID[p.PPID]; ok && !seen[parent.PID]; parent, ok = byPID[parent.PPID] {
		if unmarkedTaskScript(parent) {
			return true
		}
		seen[parent.PID] = true
	}
	return false
}

func descendants(root Process, procs []Process) []Process {
	children := make(map[int][]Process)
	for _, q := range procs {
		children[q.PPID] = append(children[q.PPID], q)
	}
	var out []Process
	queue := []int{root.PID}
	seen := map[int]bool{root.PID: true}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, child := range children[pid] {
			if seen[child.PID] {
				continue
			}
			seen[child.PID] = true
			out = append(out, child)
			queue = append(queue, child.PID)
		}
	}
	return out
}
