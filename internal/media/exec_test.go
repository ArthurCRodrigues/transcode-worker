package media

import (
	"bytes"
	"strings"
	"testing"
)

func TestRingBuffer(t *testing.T) {
	r := newRingBuffer(8)
	if got := r.Bytes(); len(got) != 0 {
		t.Fatalf("empty ring: %q", got)
	}
	steps := []struct{ write, want string }{
		{"abc", "abc"},
		{"defgh", "abcdefgh"},        // exactly full
		{"ij", "cdefghij"},           // wraps
		{"klmnopqrstuv", "opqrstuv"}, // longer than the buffer
		{"", "opqrstuv"},
		{"w", "pqrstuvw"},
	}
	for _, s := range steps {
		n, err := r.Write([]byte(s.write))
		if n != len(s.write) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", s.write, n, err)
		}
		if got := string(r.Bytes()); got != s.want {
			t.Fatalf("after %q: %q, want %q", s.write, got, s.want)
		}
	}
}

func TestRingBufferMegabytes(t *testing.T) {
	r := newRingBuffer(stderrKeep)
	chunk := bytes.Repeat([]byte("frame=1 fps=2\r"), 1000)
	for range 100 {
		_, _ = r.Write(chunk)
	}
	_, _ = r.Write([]byte("\nError: the real problem\n"))
	if len(r.Bytes()) != stderrKeep {
		t.Fatalf("ring holds %d bytes", len(r.Bytes()))
	}
	tail := r.Tail(3, 200)
	if !strings.HasSuffix(tail, "Error: the real problem") {
		t.Fatalf("tail %q", tail)
	}
	if strings.Count(tail, " | ") != 2 {
		t.Fatalf("tail should hold 3 lines: %q", tail)
	}
}

func TestRingBufferTailTruncatesUTF8(t *testing.T) {
	r := newRingBuffer(64)
	_, _ = r.Write([]byte(strings.Repeat("é", 40))) // 80 bytes: the cut lands mid-rune
	tail := r.Tail(5, 10)
	if !strings.HasPrefix(tail, "…") || !strings.ContainsRune(tail, 'é') || strings.ContainsRune(tail, '�') {
		t.Fatalf("tail %q", tail)
	}
}

func TestLimitedBuffer(t *testing.T) {
	b := &limitedBuffer{max: 5}
	n, _ := b.Write([]byte("abc"))
	if n != 3 || b.truncated {
		t.Fatal("unexpected truncation")
	}
	n, _ = b.Write([]byte("defg"))
	if n != 4 || !b.truncated || b.buf.String() != "abcde" {
		t.Fatalf("got %q truncated=%v", b.buf.String(), b.truncated)
	}
	d := &limitedBuffer{}
	_, _ = d.Write([]byte("x"))
	if d.truncated || d.buf.Len() != 0 {
		t.Fatal("max 0 should discard silently")
	}
}
