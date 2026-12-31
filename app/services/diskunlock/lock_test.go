package diskunlock

import (
	"errors"
	"strings"
	"testing"
)

type fakeLockSystem struct {
	mounted bool
	open    bool
	calls   []string
	failOn  string
}

func (f *fakeLockSystem) Mounted(string) (bool, error) { return f.mounted, nil }
func (f *fakeLockSystem) MapperOpen(string) bool       { return f.open }
func (f *fakeLockSystem) record(call string) error {
	f.calls = append(f.calls, call)
	if call == f.failOn {
		return errors.New(call + " failed")
	}
	return nil
}
func (f *fakeLockSystem) Unmount(mountPoint string) error { return f.record("umount " + mountPoint) }
func (f *fakeLockSystem) CloseLUKS(name string) error     { return f.record("close " + name) }
func (f *fakeLockSystem) DetachLoop(file string) error    { return f.record("detach " + file) }

var lockCfg = Config{ContainerFile: "/srv/selfhost-vault.img", MapperName: "selfhost-data", MountPoint: "/srv/selfhost-data"}

func TestLockUnmountsClosesAndDetachesInOrder(t *testing.T) {
	sys := &fakeLockSystem{mounted: true, open: true}

	if err := Lock(sys, lockCfg); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sys.calls, "|"); got != "umount /srv/selfhost-data|close selfhost-data|detach /srv/selfhost-vault.img" {
		t.Fatalf("calls = %s", got)
	}
}

func TestLockSkipsWhatIsAlreadyDone(t *testing.T) {
	sys := &fakeLockSystem{}

	if err := Lock(sys, lockCfg); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sys.calls, "|"); got != "detach /srv/selfhost-vault.img" {
		t.Fatalf("calls = %s", got)
	}
}

func TestLockStopsWhenTheUnmountFails(t *testing.T) {
	sys := &fakeLockSystem{mounted: true, open: true, failOn: "umount /srv/selfhost-data"}

	if err := Lock(sys, lockCfg); err == nil {
		t.Fatal("expected the unmount error")
	}
	if len(sys.calls) != 1 {
		t.Fatalf("closed the container under a mounted filesystem: %v", sys.calls)
	}
}
