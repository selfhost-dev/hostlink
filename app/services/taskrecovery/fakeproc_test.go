package taskrecovery

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
	// fds maps a file descriptor to its link target, e.g. "1" -> "pipe:[11]".
	fds map[string]string
}

// fakeProcFS is a fake /proc a Finder reads.
type fakeProcFS struct {
	t     *testing.T
	root  string
	mu    sync.Mutex
	procs map[int]fakeProc
}

func newFakeProcFS(t *testing.T) *fakeProcFS {
	return &fakeProcFS{t: t, root: t.TempDir(), procs: map[int]fakeProc{}}
}

func (f *fakeProcFS) finder() *Finder {
	return &Finder{ProcRoot: f.root, SelfPID: 1}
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
	fdDir := filepath.Join(dir, "fd")
	_ = os.RemoveAll(fdDir)
	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	for fd, target := range p.fds {
		if err := os.Symlink(target, filepath.Join(fdDir, fd)); err != nil {
			f.t.Fatal(err)
		}
	}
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

func (f *fakeProcFS) exists(pid int) bool {
	_, err := os.Stat(filepath.Join(f.root, strconv.Itoa(pid)))
	return err == nil
}

// markedShell is the shell an agent with the markers starts for a task: its own group leader.
// Its output is not a pipe here; pipedShell's is.
func markedShell(pid int, taskID, attemptID string) fakeProc {
	return fakeProc{
		pid: pid, ppid: 1, pgid: pid,
		env:     append([]string{"PATH=/usr/bin"}, task.MarkerEnv(taskID, attemptID, 4242)...),
		cmdline: []string{"/bin/sh", "-c", "/tmp/123_script.sh"},
		cgroup:  "0::/system.slice/hostlink-task-4242-1.scope\n",
	}
}

// pipedShell is markedShell with its stdout and stderr on the pipes the previous agent read.
func pipedShell(pid int, taskID, attemptID string) fakeProc {
	p := markedShell(pid, taskID, attemptID)
	p.fds = map[string]string{"0": "/dev/null", "1": "pipe:[11]", "2": "pipe:[12]"}
	return p
}
