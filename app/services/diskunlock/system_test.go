package diskunlock

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type recordedCall struct {
	name  string
	args  []string
	stdin []byte
}

type fakeRunner struct {
	calls   []recordedCall
	outputs map[string]string
	fail    map[string]error
}

func (f *fakeRunner) run(name string, args []string, stdin []byte) (string, error) {
	f.calls = append(f.calls, recordedCall{name: name, args: args, stdin: append([]byte(nil), stdin...)})
	key := name + " " + strings.Join(args, " ")
	if err, ok := f.fail[key]; ok {
		return "", err
	}
	return f.outputs[key], nil
}

func TestOpenLUKSPassesTheKeyOnStdinOnly(t *testing.T) {
	runner := &fakeRunner{}
	sys := &LinuxSystem{run: runner.run}
	key := []byte("secret-disk-key-bytes")

	if err := sys.OpenLUKS("/dev/loop3", "selfhost-data", key); err != nil {
		t.Fatal(err)
	}
	call := runner.calls[0]
	if call.name != "cryptsetup" || strings.Join(call.args, " ") != "open --type luks2 --key-file=- /dev/loop3 selfhost-data" {
		t.Fatalf("call = %+v", call)
	}
	if !bytes.Equal(call.stdin, key) {
		t.Fatal("the key was not passed on stdin")
	}
	for _, arg := range call.args {
		if strings.Contains(arg, string(key)) {
			t.Fatal("the key appears in cryptsetup's arguments")
		}
	}
}

func TestAttachLoopReusesAnAttachedFileAndUsesDirectIO(t *testing.T) {
	attached := &fakeRunner{outputs: map[string]string{"losetup -j /srv/vault.img": "/dev/loop2: []: (/srv/vault.img)\n"}}
	dev, err := (&LinuxSystem{run: attached.run}).AttachLoop("/srv/vault.img")
	if err != nil || dev != "/dev/loop2" || len(attached.calls) != 1 {
		t.Fatalf("dev=%q err=%v calls=%+v", dev, err, attached.calls)
	}

	fresh := &fakeRunner{outputs: map[string]string{"losetup --find --show --direct-io=on /srv/vault.img": "/dev/loop5\n"}}
	dev, err = (&LinuxSystem{run: fresh.run}).AttachLoop("/srv/vault.img")
	if err != nil || dev != "/dev/loop5" {
		t.Fatalf("dev=%q err=%v calls=%+v", dev, err, fresh.calls)
	}
}

func TestMountedReadsMountpoint(t *testing.T) {
	yes := &fakeRunner{}
	if mounted, err := (&LinuxSystem{run: yes.run}).Mounted("/srv/data"); err != nil || !mounted {
		t.Fatalf("mounted=%v err=%v", mounted, err)
	}
	no := &fakeRunner{fail: map[string]error{"mountpoint -q /srv/data": errors.New("exit status 32")}}
	if mounted, err := (&LinuxSystem{run: no.run}).Mounted("/srv/data"); err != nil || mounted {
		t.Fatalf("mounted=%v err=%v", mounted, err)
	}
}

func TestMountCreatesTheMountPoint(t *testing.T) {
	runner := &fakeRunner{}
	dir := filepath.Join(t.TempDir(), "data")

	if err := (&LinuxSystem{run: runner.run}).Mount("/dev/mapper/selfhost-data", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("the mount point was not created")
	}
	if got := runner.calls[0].name + " " + strings.Join(runner.calls[0].args, " "); got != "mount /dev/mapper/selfhost-data "+dir {
		t.Fatalf("call = %s", got)
	}
}
