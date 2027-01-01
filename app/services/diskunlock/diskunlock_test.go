package diskunlock

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"hostlink/internal/apiserver"
	hlcrypto "hostlink/internal/crypto"
)

type fakeKeys struct {
	publicKey *rsa.PublicKey
	key       []byte
	errs      []error
	sealFor   func(nonce string) string
	requests  []apiserver.DiskKeyRequest
	reports   []apiserver.DiskUnlockReport
	agentIDs  []string
}

func (f *fakeKeys) DiskKey(_ context.Context, agentID string, req apiserver.DiskKeyRequest) (*apiserver.DiskKeyResponse, error) {
	f.agentIDs = append(f.agentIDs, agentID)
	f.requests = append(f.requests, req)
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		if err != nil {
			return nil, err
		}
	}
	binding := req.Nonce
	if f.sealFor != nil {
		binding = f.sealFor(req.Nonce)
	}
	sealed, err := hlcrypto.SealEnv(map[string]string{"DISK_KEY": base64.StdEncoding.EncodeToString(f.key)}, BindingPrefix+binding, f.publicKey)
	if err != nil {
		return nil, err
	}
	return &apiserver.DiskKeyResponse{Sealed: sealed}, nil
}

func (f *fakeKeys) ReportDiskUnlock(_ context.Context, _ string, report apiserver.DiskUnlockReport) error {
	f.reports = append(f.reports, report)
	return nil
}

type fakeSystem struct {
	notEmpty    bool
	mounted     bool
	containerOK bool
	mapperOpen  bool
	calls       []string
	openedKey   []byte
	openErr     error
}

func (s *fakeSystem) Mounted(mountPoint string) (bool, error) {
	s.calls = append(s.calls, "mounted "+mountPoint)
	return s.mounted, nil
}

func (s *fakeSystem) MountPointEmpty(mountPoint string) (bool, error) {
	s.calls = append(s.calls, "empty "+mountPoint)
	return !s.notEmpty, nil
}

func (s *fakeSystem) ContainerExists(file string) bool {
	s.calls = append(s.calls, "exists "+file)
	return s.containerOK
}

func (s *fakeSystem) MapperOpen(name string) bool {
	s.calls = append(s.calls, "mapper "+name)
	return s.mapperOpen
}

func (s *fakeSystem) AttachLoop(file string) (string, error) {
	s.calls = append(s.calls, "losetup "+file)
	return "/dev/loop7", nil
}

func (s *fakeSystem) OpenLUKS(device, name string, key []byte) error {
	s.calls = append(s.calls, "cryptsetup open "+device+" "+name)
	s.openedKey = append([]byte(nil), key...)
	return s.openErr
}

func (s *fakeSystem) Mount(device, mountPoint string) error {
	s.calls = append(s.calls, "mount "+device+" "+mountPoint)
	return nil
}

func newKeyPair(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

type harness struct {
	unlocker *Unlocker
	keys     *fakeKeys
	sys      *fakeSystem
	logs     *bytes.Buffer
	sleeps   []time.Duration
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	private := newKeyPair(t)
	diskKey := make([]byte, 64)
	if _, err := rand.Read(diskKey); err != nil {
		t.Fatal(err)
	}
	h := &harness{
		keys: &fakeKeys{publicKey: &private.PublicKey, key: diskKey},
		sys:  &fakeSystem{containerOK: true},
		logs: &bytes.Buffer{},
	}
	h.unlocker = New(h.keys, h.sys, "agt_test", private, Config{
		ContainerFile: "/srv/selfhost-vault.img",
		MapperName:    "selfhost-data",
		MountPoint:    "/srv/selfhost-data",
		InitialDelay:  time.Second,
		MaxDelay:      8 * time.Second,
	}, log.New(h.logs, "", 0))
	h.unlocker.sleep = func(ctx context.Context, d time.Duration) error {
		h.sleeps = append(h.sleeps, d)
		return ctx.Err()
	}
	return h
}

func TestAlreadyMountedAsksForNothing(t *testing.T) {
	h := newHarness(t)
	h.sys.mounted = true

	if err := h.unlocker.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.keys.requests) != 0 {
		t.Fatalf("asked for the key %d times on a mounted disk", len(h.keys.requests))
	}
	if len(h.keys.reports) != 1 || h.keys.reports[0].Status != StatusUnlocked || h.keys.reports[0].Reason != "already_mounted" {
		t.Fatalf("reports = %+v", h.keys.reports)
	}
}

func TestUnlocksWithTheKeyOnStdinAndMounts(t *testing.T) {
	h := newHarness(t)

	if err := h.unlocker.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(h.sys.openedKey, h.keys.key) {
		t.Fatal("cryptsetup did not get the key the control plane sealed")
	}
	want := []string{
		"mounted /srv/selfhost-data",
		"exists /srv/selfhost-vault.img",
		"empty /srv/selfhost-data",
		"mapper selfhost-data",
		"losetup /srv/selfhost-vault.img",
		"cryptsetup open /dev/loop7 selfhost-data",
		"mount /dev/mapper/selfhost-data /srv/selfhost-data",
	}
	if strings.Join(h.sys.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls = %v", h.sys.calls)
	}
	if h.keys.agentIDs[0] != "agt_test" || len(h.keys.requests[0].Nonce) < 32 {
		t.Fatalf("request = %+v for %v", h.keys.requests, h.keys.agentIDs)
	}
	if got := h.keys.reports[len(h.keys.reports)-1]; got.Status != StatusUnlocked {
		t.Fatalf("last report = %+v", got)
	}
}

func TestTheKeyNeverReachesTheLog(t *testing.T) {
	h := newHarness(t)

	if err := h.unlocker.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, form := range []string{base64.StdEncoding.EncodeToString(h.keys.key), string(h.keys.key)} {
		if strings.Contains(h.logs.String(), form) {
			t.Fatal("the disk key appears in the log")
		}
	}
	for _, report := range h.keys.reports {
		if strings.Contains(report.Reason, base64.StdEncoding.EncodeToString(h.keys.key)) {
			t.Fatal("the disk key appears in a report")
		}
	}
}

func TestAnAnswerSealedForAnotherRequestIsRefusedAndAskedAgain(t *testing.T) {
	h := newHarness(t)
	calls := 0
	h.keys.sealFor = func(nonce string) string {
		calls++
		if calls == 1 {
			return "an-older-nonce"
		}
		return nonce
	}

	if err := h.unlocker.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.keys.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(h.keys.requests))
	}
	if h.keys.requests[0].Nonce == h.keys.requests[1].Nonce {
		t.Fatal("a nonce was used twice")
	}
	if h.keys.reports[0].Status != StatusFailed || h.keys.reports[0].Reason != "sealed_key_unreadable" {
		t.Fatalf("first report = %+v", h.keys.reports[0])
	}
	if strings.Count(strings.Join(h.sys.calls, "|"), "cryptsetup open") != 1 {
		t.Fatalf("calls = %v", h.sys.calls)
	}
}

func TestAnUnreachableControlPlaneIsRetriedWithACappedBackoff(t *testing.T) {
	h := newHarness(t)
	down := errors.New("dial tcp: connection refused")
	h.keys.errs = []error{down, down, down, down, down, nil}

	if err := h.unlocker.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second}
	if len(h.sleeps) != len(want) {
		t.Fatalf("sleeps = %v", h.sleeps)
	}
	for i := range want {
		if h.sleeps[i] != want[i] {
			t.Fatalf("sleeps = %v, want %v", h.sleeps, want)
		}
	}
	if !strings.Contains(h.logs.String(), "connection refused") {
		t.Fatal("the reason for waiting is not logged")
	}
}

func TestARefusalIsLoggedAndAskedAgain(t *testing.T) {
	h := newHarness(t)
	h.keys.errs = []error{&apiserver.APIError{StatusCode: 403, Message: "not the project's current server"}, nil}

	if err := h.unlocker.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.logs.String(), "refused") || !strings.Contains(h.logs.String(), "not the project's current server") {
		t.Fatalf("log = %q", h.logs.String())
	}
	if len(h.keys.requests) != 2 {
		t.Fatalf("requests = %d", len(h.keys.requests))
	}
}

func TestAStoppedRunOpensNothing(t *testing.T) {
	h := newHarness(t)
	h.keys.errs = []error{errors.New("timeout")}
	ctx, cancel := context.WithCancel(context.Background())
	h.unlocker.sleep = func(context.Context, time.Duration) error {
		cancel()
		return context.Canceled
	}

	if err := h.unlocker.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(strings.Join(h.sys.calls, "|"), "cryptsetup") {
		t.Fatal("opened the disk after the run was stopped")
	}
}

func TestAnOpenMapperIsOnlyMounted(t *testing.T) {
	h := newHarness(t)
	h.sys.mapperOpen = true

	if err := h.unlocker.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.keys.requests) != 0 {
		t.Fatal("asked for the key although the mapper is already open")
	}
	if !strings.Contains(strings.Join(h.sys.calls, "|"), "mount /dev/mapper/selfhost-data /srv/selfhost-data") {
		t.Fatalf("calls = %v", h.sys.calls)
	}
}

func TestAMissingContainerFails(t *testing.T) {
	h := newHarness(t)
	h.sys.containerOK = false

	err := h.unlocker.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no encrypted container") {
		t.Fatalf("err = %v", err)
	}
	if len(h.keys.requests) != 0 {
		t.Fatal("asked for a key without a container")
	}
}

func TestAFailedOpenIsReportedAndAskedAgain(t *testing.T) {
	h := newHarness(t)
	h.sys.openErr = errors.New("No key available with this passphrase")
	attempts := 0
	original := h.sys
	h.unlocker.system = &flakyOpen{fakeSystem: original, fail: 1, attempts: &attempts}

	if err := h.unlocker.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.keys.reports[0].Status != StatusFailed || !strings.HasPrefix(h.keys.reports[0].Reason, "open_failed") {
		t.Fatalf("reports = %+v", h.keys.reports)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d", attempts)
	}
}

type flakyOpen struct {
	*fakeSystem
	fail     int
	attempts *int
}

func (f *flakyOpen) OpenLUKS(device, name string, key []byte) error {
	*f.attempts++
	if *f.attempts <= f.fail {
		return f.fakeSystem.openErr
	}
	f.fakeSystem.calls = append(f.fakeSystem.calls, "cryptsetup open "+device+" "+name)
	f.fakeSystem.openedKey = append([]byte(nil), key...)
	return nil
}

type stepFailures struct {
	*fakeSystem
	attachFails int
	mountFails  int
	mountedErr  error
	attaches    int
	mounts      int
}

func (s *stepFailures) Mounted(mountPoint string) (bool, error) {
	if s.mountedErr != nil {
		return false, s.mountedErr
	}
	return s.fakeSystem.Mounted(mountPoint)
}

func (s *stepFailures) AttachLoop(file string) (string, error) {
	s.attaches++
	if s.attaches <= s.attachFails {
		return "", errors.New("losetup: failed to set up loop device")
	}
	return s.fakeSystem.AttachLoop(file)
}

func (s *stepFailures) Mount(device, mountPoint string) error {
	s.mounts++
	if s.mounts <= s.mountFails {
		return errors.New("mount: wrong fs type")
	}
	return s.fakeSystem.Mount(device, mountPoint)
}

func TestAFailedAttachIsReportedAndRetried(t *testing.T) {
	h := newHarness(t)
	steps := &stepFailures{fakeSystem: h.sys, attachFails: 1}
	h.unlocker.system = steps

	if err := h.unlocker.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if steps.attaches != 2 {
		t.Fatalf("attaches = %d", steps.attaches)
	}
	if h.keys.reports[0].Status != StatusFailed || h.keys.reports[0].Reason != "attach_failed" {
		t.Fatalf("reports = %+v", h.keys.reports)
	}
	if got := h.keys.reports[len(h.keys.reports)-1]; got.Status != StatusUnlocked {
		t.Fatalf("last report = %+v", got)
	}
}

func TestAFailedMountIsReportedAndRetriedWithoutAskingForTheKeyAgain(t *testing.T) {
	h := newHarness(t)
	steps := &stepFailures{fakeSystem: h.sys, mountFails: 2}
	h.unlocker.system = steps

	if err := h.unlocker.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if steps.mounts != 3 {
		t.Fatalf("mounts = %d", steps.mounts)
	}
	if len(h.keys.requests) != 1 {
		t.Fatalf("asked for the key %d times; the disk was already open", len(h.keys.requests))
	}
	if h.keys.reports[0].Reason != "mount_failed" {
		t.Fatalf("reports = %+v", h.keys.reports)
	}
}

func TestAnAnswerWithoutAUsableKeyIsUnreadable(t *testing.T) {
	for _, value := range []string{"", "not base64 !!"} {
		h := newHarness(t)
		calls := 0
		private := newKeyPair(t)
		h.unlocker.privateKey = private
		h.keys.publicKey = &private.PublicKey
		original := h.keys.key
		h.keys.key = nil
		h.keys.sealFor = func(nonce string) string { return nonce }
		h.unlocker.keys = &customAnswer{fakeKeys: h.keys, value: func() string {
			calls++
			if calls == 1 {
				return value
			}
			return base64.StdEncoding.EncodeToString(original)
		}}

		if err := h.unlocker.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if h.keys.reports[0].Reason != "sealed_key_unreadable" {
			t.Fatalf("%q: reports = %+v", value, h.keys.reports)
		}
		if !bytes.Equal(h.sys.openedKey, original) {
			t.Fatalf("%q: opened with the wrong key", value)
		}
	}
}

type customAnswer struct {
	*fakeKeys
	value func() string
}

func (c *customAnswer) DiskKey(_ context.Context, agentID string, req apiserver.DiskKeyRequest) (*apiserver.DiskKeyResponse, error) {
	c.agentIDs = append(c.agentIDs, agentID)
	c.requests = append(c.requests, req)
	sealed, err := hlcrypto.SealEnv(map[string]string{"DISK_KEY": c.value()}, BindingPrefix+req.Nonce, c.publicKey)
	if err != nil {
		return nil, err
	}
	return &apiserver.DiskKeyResponse{Sealed: sealed}, nil
}

func TestAMountedCheckThatFailsStopsTheRun(t *testing.T) {
	h := newHarness(t)
	h.unlocker.system = &stepFailures{fakeSystem: h.sys, mountedErr: errors.New("open /proc/self/mountinfo: permission denied")}

	err := h.unlocker.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "mountinfo") {
		t.Fatalf("err = %v", err)
	}
	if len(h.keys.requests) != 0 {
		t.Fatal("asked for the key without knowing whether the disk is mounted")
	}
}

func TestANonEmptyMountPointIsRefusedSoNothingIsHidden(t *testing.T) {
	h := newHarness(t)
	h.sys.notEmpty = true

	err := h.unlocker.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("err = %v", err)
	}
	if len(h.keys.requests) != 0 || strings.Contains(strings.Join(h.sys.calls, "|"), "mount /dev") {
		t.Fatalf("calls = %v, requests = %d", h.sys.calls, len(h.keys.requests))
	}
	if h.keys.reports[0].Reason != "mount_point_not_empty" {
		t.Fatalf("reports = %+v", h.keys.reports)
	}
}

func TestAMissingContainerIsReported(t *testing.T) {
	h := newHarness(t)
	h.sys.containerOK = false

	_ = h.unlocker.Run(context.Background())
	if len(h.keys.reports) != 1 || h.keys.reports[0].Reason != "no_container" {
		t.Fatalf("reports = %+v", h.keys.reports)
	}
}

func TestAStoppedRunReportsTheTimeout(t *testing.T) {
	h := newHarness(t)
	h.keys.errs = []error{errors.New("timeout")}
	ctx, cancel := context.WithCancel(context.Background())
	h.unlocker.sleep = func(context.Context, time.Duration) error {
		cancel()
		return context.Canceled
	}

	_ = h.unlocker.Run(ctx)
	last := h.keys.reports[len(h.keys.reports)-1]
	if last.Status != StatusFailed || last.Reason != "timeout" {
		t.Fatalf("reports = %+v", h.keys.reports)
	}
}

func TestARepeatedFailureIsReportedAndLoggedAtMostEveryTenMinutes(t *testing.T) {
	h := newHarness(t)
	clock := time.Date(2027, 1, 2, 3, 0, 0, 0, time.UTC)
	h.unlocker.now = func() time.Time { return clock }
	attempts := 0
	h.unlocker.system = &flakyOpen{fakeSystem: h.sys, fail: 30, attempts: &attempts}
	h.sys.openErr = errors.New("No key available with this passphrase")
	h.unlocker.sleep = func(ctx context.Context, d time.Duration) error {
		clock = clock.Add(time.Minute)
		return nil
	}

	if err := h.unlocker.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	failures := 0
	for _, r := range h.keys.reports {
		if r.Reason == "open_failed" {
			failures++
		}
	}
	if failures != 3 {
		t.Fatalf("open_failed reported %d times over 30 minutes, want 3", failures)
	}
	if n := strings.Count(h.logs.String(), "open_failed"); n != 3 {
		t.Fatalf("open_failed logged %d times, want 3", n)
	}
}
