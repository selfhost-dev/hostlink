package taskoutput

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpoolIsTheSameDirectoryForTheSameAttemptInAnotherProcess(t *testing.T) {
	root := privateRoot(t)

	first := New(root, "tsk_1", "att_1")

	assert.Equal(t, first.Dir(), New(root, "tsk_1", "att_1").Dir())
	assert.NotEqual(t, first.Dir(), New(root, "tsk_1", "att_2").Dir())
	assert.NotEqual(t, first.Dir(), New(root, "tsk_2", "att_1").Dir())
	assert.Equal(t, root, filepath.Dir(first.Dir()))
}

func TestSpoolStaysUnderItsRootWhateverTheIDs(t *testing.T) {
	root := privateRoot(t)

	for _, ids := range [][2]string{{"../../etc", "x"}, {"a/b", "../c"}, {"", ""}, {".", ".."}} {
		dir := New(root, ids[0], ids[1]).Dir()
		assert.Equal(t, root, filepath.Dir(dir), "ids %q", ids)
		assert.False(t, strings.HasPrefix(filepath.Base(dir), "."), "ids %q gave %s", ids, dir)
	}
}

func TestCreateStartsFromAnEmptySpool(t *testing.T) {
	spool := New(privateRoot(t), "tsk_1", "att_1")
	require.NoError(t, os.MkdirAll(spool.Dir(), 0o700))
	require.NoError(t, os.WriteFile(spool.ExitPath(), []byte("3\n"), 0o600))
	require.NoError(t, os.WriteFile(spool.StdoutPath(), []byte("stale"), 0o600))

	files, err := spool.Create(false)
	require.NoError(t, err)
	files.Close()

	_, ended := spool.ExitCode()
	assert.False(t, ended, "a stale exit file is gone")
	data, err := os.ReadFile(spool.StdoutPath())
	require.NoError(t, err)
	assert.Empty(t, data)
	info, err := os.Stat(spool.Dir())
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	for _, path := range []string{spool.StdoutPath(), spool.StderrPath()} {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), path)
	}
}

func TestCreateRefusesAnExistingRootOthersCanAccess(t *testing.T) {
	for _, mode := range []os.FileMode{0o755, 0o777, 0o750, 0o701} {
		root := t.TempDir()
		require.NoError(t, os.Chmod(root, mode))

		_, err := New(root, "tsk_1", "att_1").Create(false)

		assert.ErrorContains(t, err, "must be private", "mode %o", mode)
		info, statErr := os.Stat(root)
		require.NoError(t, statErr)
		assert.Equal(t, mode, info.Mode().Perm(), "an existing directory is never chmodded")
	}
}

func TestCreateRefusesAStickyRoot(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Chmod(root, 0o700|os.ModeSticky))

	_, err := New(root, "tsk_1", "att_1").Create(false)

	assert.ErrorContains(t, err, "must be private")
}

func TestCreateUsesAnExistingPrivateRoot(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Chmod(root, 0o700))

	files, err := New(root, "tsk_1", "att_1").Create(false)

	require.NoError(t, err)
	files.Close()
}

func TestCreateMakesAMissingRootPrivate(t *testing.T) {
	root := filepath.Join(t.TempDir(), "task_output")

	files, err := New(root, "tsk_1", "att_1").Create(false)
	require.NoError(t, err)
	files.Close()

	info, err := os.Stat(root)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

func TestCreateRefusesASymlinkedRoot(t *testing.T) {
	target := t.TempDir()
	root := filepath.Join(t.TempDir(), "task_output")
	require.NoError(t, os.Symlink(target, root))

	_, err := New(root, "tsk_1", "att_1").Create(false)

	assert.ErrorContains(t, err, "not a directory")
}

func TestRemoveTruncatesTheOutputBeforeUnlinkingIt(t *testing.T) {
	spool := New(privateRoot(t), "tsk_1", "att_1")
	files, err := spool.Create(false)
	require.NoError(t, err)
	defer files.Close()
	_, err = files.Stdout.WriteString("written before removal")
	require.NoError(t, err)

	require.NoError(t, spool.Remove())

	info, err := files.Stdout.Stat()
	require.NoError(t, err)
	assert.Zero(t, info.Size(), "a writer that still holds the file no longer pins its blocks")
}

func TestSeparateSpoolHasAFilePerStream(t *testing.T) {
	spool := New(privateRoot(t), "tsk_1", "att_1")

	files, err := spool.Create(false)
	require.NoError(t, err)
	_, err = files.Stdout.WriteString("out")
	require.NoError(t, err)
	_, err = files.Stderr.WriteString("err")
	require.NoError(t, err)
	files.Close()
	require.NoError(t, os.WriteFile(spool.ExitPath(), []byte("7\n"), 0o600))

	result, ok := spool.Result()

	require.True(t, ok)
	assert.Equal(t, Result{Stdout: "out", Stderr: "err", ExitCode: 7}, result)
}

func TestCombinedSpoolInterleavesBothStreamsInOneFile(t *testing.T) {
	spool := New(privateRoot(t), "tsk_1", "att_1")

	files, err := spool.Create(true)
	require.NoError(t, err)
	_, err = files.Stdout.WriteString("a")
	require.NoError(t, err)
	_, err = files.Stderr.WriteString("b")
	require.NoError(t, err)
	_, err = files.Stdout.WriteString("c")
	require.NoError(t, err)
	files.Close()
	require.NoError(t, os.WriteFile(spool.ExitPath(), []byte("0\n"), 0o600))

	result, ok := spool.Result()

	require.True(t, ok)
	assert.Equal(t, Result{Stdout: "abc", Combined: true}, result)
}

func TestNoResultUntilTheExitFileHoldsACode(t *testing.T) {
	spool := New(privateRoot(t), "tsk_1", "att_1")
	files, err := spool.Create(false)
	require.NoError(t, err)
	files.Close()

	_, ok := spool.Result()
	assert.False(t, ok, "no exit file")

	for _, partial := range []string{"", "\n", "12x"} {
		require.NoError(t, os.WriteFile(spool.ExitPath(), []byte(partial), 0o600))
		_, ok = spool.Result()
		assert.False(t, ok, "exit file %q", partial)
	}
}

func TestNoResultForASpoolThatWasNeverCreated(t *testing.T) {
	spool := New(privateRoot(t), "tsk_1", "att_1")

	_, ok := spool.Result()

	assert.False(t, ok)
}

func TestRemoveDeletesTheSpool(t *testing.T) {
	spool := New(privateRoot(t), "tsk_1", "att_1")
	files, err := spool.Create(false)
	require.NoError(t, err)
	files.Close()

	require.NoError(t, spool.Remove())

	_, err = os.Stat(spool.Dir())
	assert.True(t, os.IsNotExist(err))
	assert.NoError(t, spool.Remove(), "removing a missing spool is fine")
}

func TestRemoveAllExceptKeepsOnlyTheGivenSpoolsAndNonSpoolEntries(t *testing.T) {
	root := privateRoot(t)
	kept := New(root, "tsk_keep", "att_keep")
	stray := New(root, "tsk_stray", "att_stray")
	for _, spool := range []Spool{kept, stray} {
		files, err := spool.Create(false)
		require.NoError(t, err)
		files.Close()
	}
	other := filepath.Join(root, "notes")
	require.NoError(t, os.WriteFile(other, nil, 0o600))

	require.NoError(t, RemoveAllExcept(root, []Spool{kept}))

	_, err := os.Stat(kept.Dir())
	assert.NoError(t, err)
	_, err = os.Stat(stray.Dir())
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(other)
	assert.NoError(t, err)
}

func TestRemoveAllExceptOnAMissingRootIsFine(t *testing.T) {
	assert.NoError(t, RemoveAllExcept(filepath.Join(t.TempDir(), "missing"), nil))
}

func TestExitRecordingShellRunsTheScriptAndRecordsItsExitCode(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "1_script.sh")
	require.NoError(t, os.WriteFile(script, []byte("echo hi\nexit 9\n"), 0o755))
	exitPath := filepath.Join(dir, "exit")

	out, err := exec.Command("/bin/sh", "-c", ExitRecordingShell, script, exitPath).Output()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 9, exitErr.ExitCode())
	assert.Equal(t, "hi\n", string(out))
	data, err := os.ReadFile(exitPath)
	require.NoError(t, err)
	assert.Equal(t, "9\n", string(data))
}

func privateRoot(t *testing.T) string {
	return filepath.Join(t.TempDir(), "task_output")
}
