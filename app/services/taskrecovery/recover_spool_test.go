package taskrecovery

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hostlink/app/jobs/taskjob"
	"hostlink/app/services/localtaskstore"
	"hostlink/app/services/taskoutput"
	"hostlink/app/services/taskreporter"
)

func spooledShell(pid int, taskID, attemptID string, spool taskoutput.Spool) fakeProc {
	p := markedShell(pid, taskID, attemptID)
	p.cmdline = []string{"/bin/sh", "-c", taskoutput.ExitRecordingShell, "/tmp/123_script.sh", spool.ExitPath()}
	p.fds = map[string]string{"0": "/dev/null", "1": spool.StdoutPath(), "2": spool.StderrPath()}
	return p
}

func writeSpool(t *testing.T, spool taskoutput.Spool, stdout, exit string) {
	t.Helper()
	files, err := spool.Create(false)
	require.NoError(t, err)
	_, err = files.Stdout.WriteString(stdout)
	require.NoError(t, err)
	files.Close()
	if exit != "" {
		require.NoError(t, os.WriteFile(spool.ExitPath(), []byte(exit+"\n"), 0o600))
	}
}

func TestRecoverAdoptsASpooledRunAsLongAsItsShellLives(t *testing.T) {
	outputDir := spoolRoot(t)
	spool := taskoutput.New(outputDir, "tsk_live", "att_live")
	fs := newFakeProcFS(t)
	fs.add(spooledShell(100, "tsk_live", "att_live", spool))
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_live", "att_live"))

	result, err := Recover(store, fs.finder(), Options{PollInterval: time.Millisecond, OutputDir: outputDir})

	require.NoError(t, err)
	require.Len(t, result.Adopted, 1)
	assert.Empty(t, result.Adopted[0].Pipes, "its output goes to files")
	assert.True(t, result.Adopted[0].live.alive())
	fs.remove(100)
	assert.False(t, result.Adopted[0].live.alive())
}

func TestRecoverReportsTheSpooledResultOfARunThatEndedWhileNoAgentRan(t *testing.T) {
	outputDir := spoolRoot(t)
	spool := taskoutput.New(outputDir, "tsk_done", "att_done")
	writeSpool(t, spool, "all done\n", "5")
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_done", "att_done"))

	result, err := Recover(store, newFakeProcFS(t).finder(), Options{PollInterval: time.Millisecond, OutputDir: outputDir})

	require.NoError(t, err)
	assert.Equal(t, localtaskstore.TaskStatusRunning, status(t, store, "tsk_done", "att_done"), "not ended as interrupted")
	assert.Equal(t, "", result.SnapshotGate()())
	job := taskjob.NewJobWithConf(taskjob.TaskJobConfig{Trigger: func(ctx context.Context, fn func() error) {}, OutputDir: outputDir})
	job.Adopt(result.AdoptedRuns())
	reporter := &recordingReporter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		job.Shutdown()
	}()
	job.Register(ctx, noFetcher{}, reporter)
	require.Eventually(t, func() bool { return len(job.RunningTasks()) == 0 }, 5*time.Second, time.Millisecond)

	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	require.Len(t, reporter.results, 1)
	assert.Equal(t, taskreporter.TaskResult{Status: "failed", Output: "all done\n", Error: "exit status 5", ExitCode: 5, ExecutionAttemptID: "att_done"}, *reporter.results[0])
	_, err = os.Stat(spool.Dir())
	assert.True(t, os.IsNotExist(err))
}

// TestRecoverReportsTheSpooledResultOfAReceivedRecordWhoseRunEnded: the previous agent process
// launched the run but stopped before it recorded the start, and the run ended before this
// process started. Its exit code shows it ran, so it is reported like a running record's, and a
// redelivery never runs it again (selfhost #7814).
func TestRecoverReportsTheSpooledResultOfAReceivedRecordWhoseRunEnded(t *testing.T) {
	for name, finder := range map[string]func(t *testing.T) *Finder{
		"proc listed":     func(t *testing.T) *Finder { return newFakeProcFS(t).finder() },
		"proc not listed": func(t *testing.T) *Finder { return &Finder{ProcRoot: t.TempDir() + "/missing"} },
	} {
		t.Run(name, func(t *testing.T) {
			outputDir := spoolRoot(t)
			spool := taskoutput.New(outputDir, "tsk_done", "att_done")
			writeSpool(t, spool, "all done\n", "0")
			store := newStore(t)
			_, err := store.RecordReceived(localtaskstore.TaskReceipt{TaskID: "tsk_done", ExecutionAttemptID: "att_done"})
			require.NoError(t, err)

			result, err := Recover(store, finder(t), Options{PollInterval: time.Millisecond, OutputDir: outputDir})

			require.NoError(t, err)
			assert.Equal(t, localtaskstore.TaskStatusRunning, status(t, store, "tsk_done", "att_done"), "recorded as started, not left received")
			require.Len(t, result.AdoptedRuns(), 1)
			assert.Equal(t, "tsk_done", result.AdoptedRuns()[0].TaskID)
			_, err = os.Stat(spool.ExitPath())
			assert.NoError(t, err, "the spooled result is kept for the report")
		})
	}
}

// TestRecoverLeavesAReceivedRecordWithoutASpooledExitForItsRedelivery: no exit code and no live
// run, so nothing shows the run was launched; the record stays received and the redelivery
// runs it (selfhost #7814).
func TestRecoverLeavesAReceivedRecordWithoutASpooledExitForItsRedelivery(t *testing.T) {
	outputDir := spoolRoot(t)
	spool := taskoutput.New(outputDir, "tsk_queued", "att_queued")
	writeSpool(t, spool, "", "")
	store := newStore(t)
	_, err := store.RecordReceived(localtaskstore.TaskReceipt{TaskID: "tsk_queued", ExecutionAttemptID: "att_queued"})
	require.NoError(t, err)

	result, err := Recover(store, newFakeProcFS(t).finder(), Options{PollInterval: time.Millisecond, OutputDir: outputDir})

	require.NoError(t, err)
	assert.Equal(t, localtaskstore.TaskStatusReceived, status(t, store, "tsk_queued", "att_queued"))
	assert.Empty(t, result.AdoptedRuns())
}

func TestRecoverEndsARunningRecordWhoseSpoolHasNoExitAndRemovesTheSpool(t *testing.T) {
	outputDir := spoolRoot(t)
	spool := taskoutput.New(outputDir, "tsk_gone", "att_gone")
	writeSpool(t, spool, "partial\n", "")
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_gone", "att_gone"))

	result, err := Recover(store, newFakeProcFS(t).finder(), Options{PollInterval: time.Millisecond, OutputDir: outputDir})

	require.NoError(t, err)
	assert.Empty(t, result.AdoptedRuns())
	assert.Equal(t, localtaskstore.TaskStatusInterrupted, status(t, store, "tsk_gone", "att_gone"))
	_, err = os.Stat(spool.Dir())
	assert.True(t, os.IsNotExist(err))
}

func TestRecoverReportsAnEndedSpooledRunBesideAnOlderAgentsRun(t *testing.T) {
	outputDir := spoolRoot(t)
	writeSpool(t, taskoutput.New(outputDir, "tsk_done", "att_done"), "ok\n", "0")
	fs := newFakeProcFS(t)
	fs.add(fakeProc{pid: 200, ppid: 1, pgid: 1223, cmdline: []string{"/bin/sh", "-c", "/tmp/9_script.sh"}, cgroup: "0::/system.slice/hostlink-task-1223-5.scope\n"})
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_done", "att_done"))
	require.NoError(t, store.RecordStarted("tsk_old", "att_old"))

	result, err := Recover(store, fs.finder(), Options{PollInterval: time.Millisecond, OutputDir: outputDir})

	require.NoError(t, err)
	var adopted []string
	for _, run := range result.AdoptedRuns() {
		adopted = append(adopted, run.TaskID)
	}
	assert.ElementsMatch(t, []string{"tsk_done", "tsk_old"}, adopted)
	require.Len(t, result.Deferred, 1)
	assert.Equal(t, "tsk_old", result.Deferred[0].TaskID)
}

func TestRecoverWithoutAnOutputDirEndsTheRecordAsBefore(t *testing.T) {
	outputDir := spoolRoot(t)
	writeSpool(t, taskoutput.New(outputDir, "tsk_done", "att_done"), "ok\n", "0")
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_done", "att_done"))

	result, err := Recover(store, newFakeProcFS(t).finder(), fastOptions)

	require.NoError(t, err)
	assert.Empty(t, result.AdoptedRuns())
	assert.Equal(t, localtaskstore.TaskStatusInterrupted, status(t, store, "tsk_done", "att_done"))
}

func TestSpooledFinalOverTheStoreIsANormalFinal(t *testing.T) {
	outputDir := spoolRoot(t)
	writeSpool(t, taskoutput.New(outputDir, "tsk_done", "att_done"), "ok\n", "0")
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_done", "att_done"))
	result, err := Recover(store, newFakeProcFS(t).finder(), Options{PollInterval: time.Millisecond, OutputDir: outputDir})
	require.NoError(t, err)
	job := taskjob.NewJobWithConf(taskjob.TaskJobConfig{Trigger: func(ctx context.Context, fn func() error) {}, OutputDir: outputDir})
	job.Adopt(result.AdoptedRuns())
	channel := &storeOutbox{storeFinalizer{store: store}}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		job.Shutdown()
	}()

	job.Register(ctx, noFetcher{}, &recordingReporter{}, channel)
	require.Eventually(t, func() bool { return len(job.RunningTasks()) == 0 }, 5*time.Second, time.Millisecond)

	assert.Equal(t, localtaskstore.TaskStatusFinal, status(t, store, "tsk_done", "att_done"))
	messages, err := store.UnackedMessages()
	require.NoError(t, err)
	require.Len(t, messages, 1)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(messages[0].Payload), &payload))
	assert.Equal(t, "completed", payload["status"])
	assert.Equal(t, "ok\n", payload["output"])
	assert.NotContains(t, payload, "interrupt_reason")
}

type storeOutbox struct {
	storeFinalizer
}

func (s *storeOutbox) SendFinal(ctx context.Context, result localtaskstore.FinalResult) error {
	return s.store.RecordFinal(result)
}

func TestRecoverRemovesEverySpoolNoAdoptedRunOrRecordNeeds(t *testing.T) {
	outputDir := spoolRoot(t)
	live := taskoutput.New(outputDir, "tsk_live", "att_live")
	ended := taskoutput.New(outputDir, "tsk_done", "att_done")
	stray := taskoutput.New(outputDir, "tsk_stray", "")
	writeSpool(t, live, "going\n", "")
	writeSpool(t, ended, "ok\n", "0")
	writeSpool(t, stray, "old\n", "0")
	fs := newFakeProcFS(t)
	fs.add(spooledShell(100, "tsk_live", "att_live", live))
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_done", "att_done"))

	_, err := Recover(store, fs.finder(), Options{PollInterval: time.Millisecond, OutputDir: outputDir})

	require.NoError(t, err)
	for spool, want := range map[taskoutput.Spool]bool{live: true, ended: true, stray: false} {
		_, err := os.Stat(spool.Dir())
		assert.Equal(t, want, err == nil, "spool %s kept", spool.Dir())
	}
}

func TestRecoverReportsEndedSpooledRunsEvenWhenProcCannotBeListed(t *testing.T) {
	outputDir := spoolRoot(t)
	ended := taskoutput.New(outputDir, "tsk_done", "att_done")
	unended := taskoutput.New(outputDir, "tsk_gone", "att_gone")
	writeSpool(t, ended, "ok\n", "0")
	writeSpool(t, unended, "partial\n", "")
	store := newStore(t)
	require.NoError(t, store.RecordStarted("tsk_done", "att_done"))
	require.NoError(t, store.RecordStarted("tsk_gone", "att_gone"))

	result, err := Recover(store, &Finder{ProcRoot: t.TempDir() + "/missing"}, Options{PollInterval: time.Millisecond, OutputDir: outputDir})

	require.NoError(t, err)
	require.Error(t, result.ScanErr)
	assert.Equal(t, "leftover_scan_failed", result.ReportGate()())
	assert.Equal(t, localtaskstore.TaskStatusRunning, status(t, store, "tsk_done", "att_done"))
	assert.Equal(t, localtaskstore.TaskStatusInterrupted, status(t, store, "tsk_gone", "att_gone"))
	require.Len(t, result.AdoptedRuns(), 1)
	assert.Equal(t, "tsk_done", result.AdoptedRuns()[0].TaskID)
	_, err = os.Stat(unended.Dir())
	assert.True(t, os.IsNotExist(err))
}

func spoolRoot(t *testing.T) string {
	return filepath.Join(t.TempDir(), "task_output")
}
