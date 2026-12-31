package diskunlock

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

type LinuxSystem struct {
	run func(name string, args []string, stdin []byte) (string, error)
}

func NewLinuxSystem() *LinuxSystem {
	return &LinuxSystem{run: runCommand}
}

func (s *LinuxSystem) Mounted(mountPoint string) (bool, error) {
	if _, err := s.run("mountpoint", []string{"-q", mountPoint}, nil); err != nil {
		return false, nil
	}
	return true, nil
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
	out, err := s.run("losetup", []string{"-j", file}, nil)
	if err == nil {
		if dev, _, found := strings.Cut(strings.TrimSpace(out), ":"); found && dev != "" {
			return dev, nil
		}
	}
	out, err = s.run("losetup", []string{"--find", "--show", "--direct-io=on", file}, nil)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func (s *LinuxSystem) OpenLUKS(device, name string, key []byte) error {
	_, err := s.run("cryptsetup", []string{"open", "--type", "luks2", "--key-file=-", device, name}, key)
	return err
}

func (s *LinuxSystem) Mount(device, mountPoint string) error {
	if err := os.MkdirAll(mountPoint, 0o700); err != nil {
		return err
	}
	_, err := s.run("mount", []string{device, mountPoint}, nil)
	return err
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
