package taskoutput

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadCappedReturnsASmallFileWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	require.NoError(t, os.WriteFile(path, []byte("hello"), 0o600))

	got, err := ReadCapped(path, 16)

	require.NoError(t, err)
	assert.Equal(t, "hello", got)
}

func TestReadCappedKeepsTheHeadAndTailOfALargeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	require.NoError(t, os.WriteFile(path, []byte("HEAD"+strings.Repeat("x", 100)+"TAIL"), 0o600))

	got, err := ReadCapped(path, 8+markerReserve)

	require.NoError(t, err)
	assert.Equal(t, "HEAD"+TruncationMarker(100)+"TAIL", got)
	assert.LessOrEqual(t, len(got), 8+markerReserve)
}

func TestReadCappedOfAMissingFileIsEmpty(t *testing.T) {
	got, err := ReadCapped(filepath.Join(t.TempDir(), "missing"), 8)

	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestCappedWriterKeepsTheHeadAndTailOfWhatIsWritten(t *testing.T) {
	w := NewCapped(8 + markerReserve)

	for _, part := range []string{"HE", "AD", strings.Repeat("x", 50), "xxxxxxxxxx", "TA", "IL"} {
		n, err := w.Write([]byte(part))
		require.NoError(t, err)
		require.Equal(t, len(part), n)
	}

	assert.Equal(t, "HEAD"+TruncationMarker(60)+"TAIL", w.String())
	assert.LessOrEqual(t, len(w.String()), 8+markerReserve)
	assert.LessOrEqual(t, cap(w.tail), 3*4)
}

func TestCappedWriterUnderItsLimitIsTheWholeOutput(t *testing.T) {
	w := NewCapped(8 + markerReserve)
	_, _ = w.Write([]byte("abc"))
	_, _ = w.Write([]byte("defgh"))

	assert.Equal(t, "abcdefgh", w.String())
}

func TestResultOfAHugeSpoolIsBounded(t *testing.T) {
	spool := New(privateRoot(t), "tsk_big", "att_big")
	files, err := spool.Create(false)
	require.NoError(t, err)
	chunk := []byte(strings.Repeat("y", 1<<20))
	for i := 0; i < 20; i++ {
		_, err := files.Stdout.Write(chunk)
		require.NoError(t, err)
	}
	_, err = files.Stderr.WriteString("small")
	require.NoError(t, err)
	files.Close()
	require.NoError(t, os.WriteFile(spool.ExitPath(), []byte("0\n"), 0o600))

	result, ok := spool.Result()

	require.True(t, ok)
	assert.LessOrEqual(t, len(result.Stdout), MaxFieldBytes)
	assert.Contains(t, result.Stdout, TruncationMarker(int64(20<<20-2*halfOf(MaxFieldBytes))))
	assert.Equal(t, "small", result.Stderr)
}

func TestCappedTextNeverExceedsTheServersFieldCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("q", 3*MaxFieldBytes)), 0o600))
	w := NewCapped(MaxFieldBytes)
	_, _ = w.Write([]byte(strings.Repeat("q", 3*MaxFieldBytes)))

	read, err := ReadCapped(path, MaxFieldBytes)

	require.NoError(t, err)
	assert.LessOrEqual(t, len(read), MaxFieldBytes)
	assert.LessOrEqual(t, len(w.String()), MaxFieldBytes)
	assert.True(t, strings.HasSuffix(read, "qqqq"))
}
