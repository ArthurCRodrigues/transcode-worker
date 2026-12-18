package media

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/procutil"
)

// waitDelay bounds how long Wait keeps reading pipes that a (killed) child's
// descendants may still hold open.
const waitDelay = 5 * time.Second

// runCapture runs a short-lived command (ffprobe, ffmpeg -version, test
// encodes) through procutil, keeping at most maxOut bytes of stdout and the
// tail of stderr. Output beyond the limits is drained and discarded, so the
// child can never block on a full pipe.
func runCapture(ctx context.Context, path string, args []string, prio procutil.Priority, maxOut int) (stdout []byte, stderrTail string, err error) {
	out := &limitedBuffer{max: maxOut}
	errs := newRingBuffer(4 << 10)
	cmd := exec.Command(path, args...)
	cmd.Stdout = out
	cmd.Stderr = errs
	cmd.WaitDelay = waitDelay
	p, err := procutil.Start(ctx, cmd, prio)
	if err != nil {
		return nil, "", err
	}
	err = p.Wait()
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("%w (%w)", ctx.Err(), err)
	}
	if err == nil && out.truncated {
		err = fmt.Errorf("output larger than %d bytes", maxOut)
	}
	return out.buf.Bytes(), errs.Tail(10, 1024), err
}

// limitedBuffer keeps the first max bytes written and drops the rest,
// remembering that it did. max <= 0 discards everything (not a truncation).
type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.max <= 0 {
		return len(p), nil
	}
	room := max(b.max-b.buf.Len(), 0)
	if len(p) > room {
		b.truncated = true
		b.buf.Write(p[:room])
	} else {
		b.buf.Write(p)
	}
	return len(p), nil
}

// ringBuffer is an io.Writer keeping only the last size bytes written. It is
// used for ffmpeg's stderr: errors are at the end, and a chatty or broken
// ffmpeg cannot grow the worker's memory.
type ringBuffer struct {
	mu   sync.Mutex
	buf  []byte
	next int  // write position
	full bool // buf has wrapped at least once
}

func newRingBuffer(size int) *ringBuffer { return &ringBuffer{buf: make([]byte, size)} }

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(p)
	size := len(r.buf)
	if size == 0 {
		return n, nil
	}
	if len(p) >= size {
		copy(r.buf, p[len(p)-size:])
		r.next, r.full = 0, true
		return n, nil
	}
	c := copy(r.buf[r.next:], p)
	if c < len(p) {
		copy(r.buf, p[c:])
		r.full = true
	}
	r.next = (r.next + len(p)) % size
	if r.next == 0 && len(p) > 0 {
		r.full = true
	}
	return n, nil
}

// Bytes returns the retained bytes in write order.
func (r *ringBuffer) Bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.full {
		return bytes.Clone(r.buf[:r.next])
	}
	out := make([]byte, 0, len(r.buf))
	out = append(out, r.buf[r.next:]...)
	return append(out, r.buf[:r.next]...)
}

// Tail returns the last maxLines non-empty lines (at most maxBytes, valid
// UTF-8), joined with " | " so it fits in a single log line or error message.
// Carriage returns count as line breaks (ffmpeg's stats use them).
func (r *ringBuffer) Tail(maxLines, maxBytes int) string {
	s := strings.ToValidUTF8(string(r.Bytes()), "")
	s = strings.ReplaceAll(s, "\r", "\n")
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	out := strings.Join(lines, " | ")
	if len(out) > maxBytes {
		out = strings.ToValidUTF8("…"+out[len(out)-maxBytes:], "")
	}
	return out
}

// lineSplitter is an io.Writer that calls fn for every line, treating both
// '\n' and '\r' as terminators. Lines longer than max are dropped whole.
// Write never fails and never blocks on fn's behalf beyond fn itself, so the
// child's pipe is always drained: the old bufio.Scanner-based reader stopped
// at its 64 KiB token limit, nobody drained the pipe any more, and ffmpeg
// blocked forever on write.
type lineSplitter struct {
	fn   func(line []byte)
	max  int
	buf  []byte
	drop bool // current line exceeded max
}

func newLineSplitter(max int, fn func([]byte)) *lineSplitter {
	return &lineSplitter{fn: fn, max: max}
}

func (s *lineSplitter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexAny(p, "\r\n")
		if i < 0 {
			s.add(p)
			break
		}
		s.add(p[:i])
		s.Flush()
		p = p[i+1:]
	}
	return n, nil
}

func (s *lineSplitter) add(b []byte) {
	if s.drop {
		return
	}
	if len(s.buf)+len(b) > s.max {
		s.drop, s.buf = true, s.buf[:0]
		return
	}
	s.buf = append(s.buf, b...)
}

// Flush emits a pending unterminated line. Call it once the writer is done.
func (s *lineSplitter) Flush() {
	if !s.drop && len(s.buf) > 0 {
		s.fn(s.buf)
	}
	s.buf, s.drop = s.buf[:0], false
}
