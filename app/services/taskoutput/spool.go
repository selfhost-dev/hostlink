package taskoutput

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const ExitRecordingShell = `/bin/sh -c "$0"; status=$?; printf '%s\n' "$status" >"$1"; exit "$status"`

type Spool struct {
	dir string
}

type Files struct {
	Stdout *os.File
	Stderr *os.File
}

type Result struct {
	Stdout   string
	Stderr   string
	Combined bool
	ExitCode int
}

func New(root, taskID, attemptID string) Spool {
	sum := sha256.Sum256([]byte(taskID + "\x00" + attemptID))
	return Spool{dir: filepath.Join(root, "run_"+safeName(taskID)+"_"+hex.EncodeToString(sum[:8]))}
}

func (s Spool) Dir() string { return s.dir }

func (s Spool) StdoutPath() string { return filepath.Join(s.dir, "stdout") }

func (s Spool) StderrPath() string { return filepath.Join(s.dir, "stderr") }

func (s Spool) CombinedPath() string { return filepath.Join(s.dir, "output") }

func (s Spool) ExitPath() string { return filepath.Join(s.dir, "exit") }

func (s Spool) Create(combined bool) (Files, error) {
	if err := ensurePrivateRoot(filepath.Dir(s.dir)); err != nil {
		return Files{}, err
	}
	if err := s.Remove(); err != nil {
		return Files{}, err
	}
	if err := os.Mkdir(s.dir, 0o700); err != nil {
		return Files{}, err
	}
	if combined {
		output, err := createFile(s.CombinedPath())
		if err != nil {
			return Files{}, err
		}
		return Files{Stdout: output, Stderr: output}, nil
	}
	stdout, err := createFile(s.StdoutPath())
	if err != nil {
		return Files{}, err
	}
	stderr, err := createFile(s.StderrPath())
	if err != nil {
		stdout.Close()
		return Files{}, err
	}
	return Files{Stdout: stdout, Stderr: stderr}, nil
}

func (f Files) Close() {
	if f.Stdout != nil {
		f.Stdout.Close()
	}
	if f.Stderr != nil && f.Stderr != f.Stdout {
		f.Stderr.Close()
	}
}

func (s Spool) ExitCode() (int, bool) {
	data, err := os.ReadFile(s.ExitPath())
	if err != nil {
		return 0, false
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, false
	}
	return code, true
}

func (s Spool) Result() (Result, bool) {
	code, ok := s.ExitCode()
	if !ok {
		return Result{}, false
	}
	if _, err := os.Lstat(s.CombinedPath()); err == nil {
		combined, err := ReadCapped(s.CombinedPath(), MaxFieldBytes)
		if err != nil {
			return Result{}, false
		}
		return Result{Stdout: combined, Combined: true, ExitCode: code}, true
	}
	stdout, err := ReadCapped(s.StdoutPath(), MaxFieldBytes)
	if err != nil {
		return Result{}, false
	}
	stderr, err := ReadCapped(s.StderrPath(), MaxFieldBytes)
	if err != nil {
		return Result{}, false
	}
	return Result{Stdout: stdout, Stderr: stderr, ExitCode: code}, true
}

func (s Spool) Remove() error {
	for _, path := range []string{s.StdoutPath(), s.StderrPath(), s.CombinedPath()} {
		if file, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW, 0); err == nil {
			_ = file.Truncate(0)
			file.Close()
		}
	}
	return os.RemoveAll(s.dir)
}

func RemoveAllExcept(root string, keep []Spool) error {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	kept := make(map[string]bool, len(keep))
	for _, spool := range keep {
		kept[spool.dir] = true
	}
	var errs []error
	for _, entry := range entries {
		dir := filepath.Join(root, entry.Name())
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "run_") || kept[dir] {
			continue
		}
		errs = append(errs, Spool{dir: dir}.Remove())
	}
	return errors.Join(errs...)
}

func createFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
}

func ensurePrivateRoot(root string) error {
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return err
		}
		dir, err := os.OpenFile(root, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		err = dir.Chmod(0o700)
		dir.Close()
		if err != nil {
			return err
		}
	}
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("task output directory %s is not a directory", root)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("task output directory %s is owned by uid %d, not %d", root, stat.Uid, os.Geteuid())
	}
	if info.Mode()&os.ModeSticky != 0 || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("task output directory %s is shared (mode %s); it must be private to the agent (0700)", root, info.Mode())
	}
	return nil
}

func safeName(id string) string {
	var b strings.Builder
	for _, r := range id {
		if r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('-')
	}
	name := b.String()
	if len(name) > 64 {
		name = name[:64]
	}
	return name
}
