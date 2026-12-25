package taskrecovery

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"hostlink/domain/task"
)

// fakeProc is one process of a fake /proc tree.
type fakeProc struct {
	pid, ppid, pgid int
	start           string
	state           string
	env             []string
	cmdline         []string
	cgroup          string
}

// fakeProcFS is a fake /proc a Finder reads; its kill removes processes as SIGKILL would,
// except the stubborn ones.
type fakeProcFS struct {
	t        *testing.T
	root     string
	mu       sync.Mutex
	procs    map[int]fakeProc
	stubborn map[int]bool
	kills    []int
}

func newFakeProcFS(t *testing.T) *fakeProcFS {
	return &fakeProcFS{t: t, root: t.TempDir(), procs: map[int]fakeProc{}, stubborn: map[int]bool{}}
}

func (f *fakeProcFS) finder() *Finder {
	return &Finder{ProcRoot: f.root, SelfPID: 1, Kill: f.kill}
}

func (f *fakeProcFS) add(p fakeProc) {
	f.t.Helper()
	if p.start == "" {
		p.start = "1000"
	}
	if p.state == "" {
		p.state = "S"
	}
	dir := filepath.Join(f.root, strconv.Itoa(p.pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	stat := fmt.Sprintf("%d (odd (comm) name) %s %d %d %d 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 %s 0 0\n", p.pid, p.state, p.ppid, p.pgid, p.pgid, p.start)
	f.write(dir, "stat", stat)
	f.write(dir, "environ", strings.Join(p.env, "\x00"))
	f.write(dir, "cmdline", strings.Join(p.cmdline, "\x00"))
	f.write(dir, "cgroup", p.cgroup)
	f.mu.Lock()
	f.procs[p.pid] = p
	f.mu.Unlock()
}

func (f *fakeProcFS) write(dir, name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeProcFS) remove(pid int) {
	f.mu.Lock()
	delete(f.procs, pid)
	f.mu.Unlock()
	_ = os.RemoveAll(filepath.Join(f.root, strconv.Itoa(pid)))
}

func (f *fakeProcFS) kill(pid int, sig syscall.Signal) error {
	f.mu.Lock()
	f.kills = append(f.kills, pid)
	var victims []int
	for _, p := range f.procs {
		if (pid < 0 && p.pgid == -pid) || p.pid == pid {
			if !f.stubborn[p.pid] {
				victims = append(victims, p.pid)
			}
		}
	}
	f.mu.Unlock()
	for _, victim := range victims {
		f.remove(victim)
	}
	return nil
}

func (f *fakeProcFS) killed() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.kills...)
}

func (f *fakeProcFS) exists(pid int) bool {
	_, err := os.Stat(filepath.Join(f.root, strconv.Itoa(pid)))
	return err == nil
}

// markedShell is the shell an agent with the markers starts for a task: its own group leader.
func markedShell(pid int, taskID, attemptID string) fakeProc {
	return fakeProc{
		pid: pid, ppid: 1, pgid: pid,
		env:     append([]string{"PATH=/usr/bin"}, task.MarkerEnv(taskID, attemptID, 4242)...),
		cmdline: []string{"/bin/sh", "-c", "/tmp/123_script.sh"},
		cgroup:  "0::/system.slice/hostlink-task-4242-1.scope\n",
	}
}
