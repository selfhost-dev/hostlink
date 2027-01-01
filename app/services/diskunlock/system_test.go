package diskunlock

import (
	"bytes"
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
	if call.name != "cryptsetup" || strings.Join(call.args, " ") != "open --type luks2 --disable-keyring --key-file=- /dev/loop3 selfhost-data" {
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

func TestMountedReadsMountinfo(t *testing.T) {
	info := filepath.Join(t.TempDir(), "mountinfo")
	content := "22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw\n" +
		"98 22 253:0 / /srv/selfhost-data rw,relatime shared:50 - ext4 /dev/mapper/selfhost-data rw\n" +
		"99 22 0:50 / /srv/with\\040space rw - tmpfs tmpfs rw\n"
	if err := os.WriteFile(info, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sys := &LinuxSystem{run: (&fakeRunner{}).run, mountinfo: info}

	for path, want := range map[string]bool{"/srv/selfhost-data": true, "/srv/selfhost-data/": true, "/srv/other": false, "/srv/with space": true} {
		got, err := sys.Mounted(path)
		if err != nil || got != want {
			t.Errorf("Mounted(%q) = %v, %v; want %v", path, got, err, want)
		}
	}
}

func TestMountedFailsWhenMountinfoCannotBeRead(t *testing.T) {
	sys := &LinuxSystem{run: (&fakeRunner{}).run, mountinfo: filepath.Join(t.TempDir(), "missing")}
	if _, err := sys.Mounted("/srv/selfhost-data"); err == nil {
		t.Fatal("expected an error for an unreadable mountinfo")
	}
}
