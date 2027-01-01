package diskunlock

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

type LinuxSystem struct {
	run       func(name string, args []string, stdin []byte) (string, error)
	mountinfo string
}

func NewLinuxSystem() *LinuxSystem {
	return &LinuxSystem{run: runCommand, mountinfo: "/proc/self/mountinfo"}
}

func (s *LinuxSystem) Mounted(mountPoint string) (bool, error) {
	data, err := os.ReadFile(s.mountinfo)
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", s.mountinfo, err)
	}
	want := filepath.Clean(mountPoint)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		if unescapeMountinfo(fields[4]) == want {
			return true, nil
		}
	}
	return false, nil
}

func (s *LinuxSystem) MountPointEmpty(mountPoint string) (bool, error) {
	dir, err := os.Open(mountPoint)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer dir.Close()
	if _, err := dir.Readdirnames(1); errors.Is(err, io.EOF) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return false, nil
}

func (s *LinuxSystem) ContainerExists(file string) bool {
	info, err := os.Stat(file)
	return err == nil && info.Mode().IsRegular()
}

func (s *LinuxSystem) MapperOpen(name string) bool {
	_, err := os.Stat("/dev/mapper/" + name)
	return err == nil
}

func (s *LinuxSystem) AttachLoop(file string) (string, error) {
	if dev := s.attachedLoop(file); dev != "" {
		return dev, nil
	}
	out, err := s.run("losetup", []string{"--find", "--show", "--direct-io=on", file}, nil)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func (s *LinuxSystem) OpenLUKS(device, name string, key []byte) error {
	_, err := s.run("cryptsetup", []string{"open", "--type", "luks2", "--disable-keyring", "--key-file=-", device, name}, key)
	return err
}

func (s *LinuxSystem) Mount(device, mountPoint string) error {
	if err := os.MkdirAll(mountPoint, 0o700); err != nil {
		return err
	}
	_, err := s.run("mount", []string{device, mountPoint}, nil)
	return err
}

func (s *LinuxSystem) Unmount(mountPoint string) error {
	_, err := s.run("umount", []string{mountPoint}, nil)
	return err
}

func (s *LinuxSystem) CloseLUKS(name string) error {
	_, err := s.run("cryptsetup", []string{"close", name}, nil)
	return err
}

func (s *LinuxSystem) DetachLoop(file string) error {
	dev := s.attachedLoop(file)
	if dev == "" {
		return nil
	}
	_, err := s.run("losetup", []string{"-d", dev}, nil)
	return err
}

func (s *LinuxSystem) attachedLoop(file string) string {
	out, err := s.run("losetup", []string{"-j", file}, nil)
	if err != nil {
		return ""
	}
	dev, _, found := strings.Cut(strings.TrimSpace(out), ":")
	if !found {
		return ""
	}
	return dev
}

func unescapeMountinfo(field string) string {
	var out strings.Builder
	for i := 0; i < len(field); i++ {
		if field[i] == '\\' && i+3 < len(field) {
			if n, err := strconv.ParseUint(field[i+1:i+4], 8, 8); err == nil {
				out.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		out.WriteByte(field[i])
	}
	return filepath.Clean(out.String())
}

func runCommand(name string, args []string, stdin []byte) (string, error) {
	cmd := exec.Command(name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
