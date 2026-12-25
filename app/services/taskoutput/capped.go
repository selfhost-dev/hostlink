package taskoutput

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
)

const MaxFieldBytes = 1 << 20

var markerReserve = len(TruncationMarker(math.MaxInt64))

func halfOf(limit int) int {
	return max((limit-markerReserve)/2, 1)
}

func TruncationMarker(dropped int64) string {
	return fmt.Sprintf("\n[hostlink: %d bytes of output truncated]\n", dropped)
}

func ReadCapped(path string, limit int) (string, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	size := info.Size()
	if size <= int64(limit) {
		data, err := io.ReadAll(io.LimitReader(file, int64(limit)))
		return string(data), err
	}
	half := int64(halfOf(limit))
	head := make([]byte, half)
	if _, err := file.ReadAt(head, 0); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	tail := make([]byte, half)
	n, err := file.ReadAt(tail, size-half)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return string(head) + TruncationMarker(size-2*half) + string(tail[:n]), nil
}

type Capped struct {
	limit int
	half  int
	head  []byte
	tail  []byte
	total int64
}

func NewCapped(limit int) *Capped {
	half := halfOf(limit)
	return &Capped{limit: limit, half: half, head: make([]byte, 0, half), tail: make([]byte, 0, 3*half)}
}

func (c *Capped) Write(p []byte) (int, error) {
	written := len(p)
	c.total += int64(written)
	if room := c.half - len(c.head); room > 0 {
		take := min(room, len(p))
		c.head = append(c.head, p[:take]...)
		p = p[take:]
	}
	if len(p) >= c.half {
		c.tail = append(c.tail[:0], p[len(p)-c.half:]...)
		return written, nil
	}
	c.tail = append(c.tail, p...)
	if len(c.tail) > 2*c.half {
		copy(c.tail, c.tail[len(c.tail)-c.half:])
		c.tail = c.tail[:c.half]
	}
	return written, nil
}

func (c *Capped) WriteString(s string) (int, error) {
	return c.Write([]byte(s))
}

func (c *Capped) String() string {
	kept := int64(len(c.head) + len(c.tail))
	if kept == c.total && kept <= int64(c.limit) {
		return string(c.head) + string(c.tail)
	}
	tail := c.tail
	if len(tail) > c.half {
		tail = tail[len(tail)-c.half:]
	}
	return string(c.head) + TruncationMarker(c.total-int64(len(c.head)+len(tail))) + string(tail)
}
