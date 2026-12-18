package media

import (
	"bytes"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxETA caps estimates; anything longer means "unknown".
const maxETA = 30 * 24 * time.Hour

// progressTracker turns ffmpeg's `-progress` output (blocks of key=value
// lines, each ending with progress=continue|end) into Progress snapshots.
//
// Keys used: out_time_us (out_time_ms is also microseconds, an old ffmpeg
// naming bug; out_time "HH:MM:SS.micro" is the last resort), fps, and speed
// ("1.5x", possibly space padded, or "N/A").
type progressTracker struct {
	duration time.Duration // media duration from ffprobe (0 = unknown)
	// onBlock, if set, is called after each complete block with whether the
	// encoded media time advanced. Called on the stdout reader goroutine.
	onBlock func(p Progress, advanced bool)

	// Block being parsed (only touched by the reader goroutine).
	outTime     time.Duration
	haveOutTime bool
	outTimeRank int // 3 = out_time_us, 2 = out_time_ms, 1 = out_time
	fps, speed  float64

	mu     sync.Mutex
	last   Progress
	blocks int
}

func newProgressTracker(duration time.Duration, onBlock func(Progress, bool)) *progressTracker {
	return &progressTracker{duration: max(duration, 0), onBlock: onBlock}
}

// Line consumes one line of -progress output.
func (t *progressTracker) Line(line []byte) {
	key, val, ok := bytes.Cut(line, []byte("="))
	if !ok {
		return
	}
	v := strings.TrimSpace(string(val))
	switch string(bytes.TrimSpace(key)) {
	case "out_time_us":
		t.setOutTime(parseMicros(v), 3)
	case "out_time_ms":
		t.setOutTime(parseMicros(v), 2)
	case "out_time":
		t.setOutTime(parseClock(v), 1)
	case "fps":
		t.fps = parseNonNeg(v)
	case "speed":
		t.speed = parseNonNeg(strings.TrimSuffix(v, "x"))
	case "progress":
		t.commit()
	}
}

func (t *progressTracker) setOutTime(d time.Duration, rank int) {
	if d < 0 || rank < t.outTimeRank {
		return
	}
	t.outTime, t.haveOutTime, t.outTimeRank = d, true, rank
}

func (t *progressTracker) commit() {
	t.mu.Lock()
	prev := t.last
	p := Progress{FPS: t.fps, Speed: t.speed, OutTime: prev.OutTime}
	if t.haveOutTime {
		p.OutTime = t.outTime
	}
	advanced := p.OutTime > prev.OutTime
	if t.duration > 0 {
		p.Percent = math.Min(100, 100*float64(p.OutTime)/float64(t.duration))
		if p.Speed > 0 && p.OutTime > 0 {
			remaining := max(t.duration-p.OutTime, 0)
			if eta := float64(remaining) / p.Speed; eta < float64(maxETA) {
				p.ETA = time.Duration(eta).Round(time.Second)
			}
		}
	}
	t.last = p
	t.blocks++
	t.mu.Unlock()

	t.haveOutTime, t.outTimeRank, t.fps, t.speed = false, 0, 0, 0
	if t.onBlock != nil {
		t.onBlock(p, advanced)
	}
}

// Snapshot returns the latest complete progress and how many blocks were seen.
func (t *progressTracker) Snapshot() (Progress, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.last, t.blocks
}

// parseMicros parses a microsecond count; "N/A" or garbage gives -1.
func parseMicros(s string) time.Duration {
	us, err := strconv.ParseInt(s, 10, 64)
	if err != nil || us < 0 {
		return -1
	}
	if us > math.MaxInt64/int64(time.Microsecond) {
		return -1
	}
	return time.Duration(us) * time.Microsecond
}

// parseClock parses "HH:MM:SS.ffffff"; garbage gives -1.
func parseClock(s string) time.Duration {
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return -1
	}
	h, err1 := strconv.ParseUint(parts[0], 10, 32)
	m, err2 := strconv.ParseUint(parts[1], 10, 8)
	sec, err3 := strconv.ParseFloat(parts[2], 64)
	if err1 != nil || err2 != nil || err3 != nil || m >= 60 || !(sec >= 0 && sec < 60) || h > 1_000_000 {
		return -1
	}
	return time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(sec*float64(time.Second))
}

// parseNonNeg parses a finite, non-negative float; anything else gives 0.
func parseNonNeg(s string) float64 {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0
	}
	return f
}
