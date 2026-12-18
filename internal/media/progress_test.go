package media

import (
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func feed(t *progressTracker, s string) {
	sp := newLineSplitter(maxProgressLine, t.Line)
	_, _ = sp.Write([]byte(s))
	sp.Flush()
}

func TestProgressTracker(t *testing.T) {
	block := func(us, speed string) string {
		clock := "00:00:01.000000"
		if us == "N/A" {
			clock = "N/A"
		}
		return "frame=10\nfps=48.5\nbitrate=N/A\nout_time_us=" + us + "\nout_time_ms=" + us +
			"\nout_time=" + clock + "\nspeed=" + speed + "\nprogress=continue\n"
	}
	cases := []struct {
		name     string
		duration time.Duration
		input    string
		want     Progress
		blocks   int
	}{
		{"basic", 10 * time.Second, block("2500000", "2x"),
			Progress{Percent: 25, FPS: 48.5, Speed: 2, ETA: 3750 * time.Millisecond, OutTime: 2500 * time.Millisecond}.roundETA(), 1},
		{"padded speed", 10 * time.Second, block("5000000", "   1x"),
			Progress{Percent: 50, FPS: 48.5, Speed: 1, ETA: 5 * time.Second, OutTime: 5 * time.Second}, 1},
		{"speed N/A gives no ETA", 10 * time.Second, block("1000000", "N/A"),
			Progress{Percent: 10, FPS: 48.5, OutTime: time.Second}, 1},
		{"N/A out time keeps previous", 10 * time.Second, block("4000000", "2x") + block("N/A", "2x"),
			Progress{Percent: 40, FPS: 48.5, Speed: 2, ETA: 3 * time.Second, OutTime: 4 * time.Second}, 2},
		{"unknown duration", 0, block("4000000", "2x"),
			Progress{FPS: 48.5, Speed: 2, OutTime: 4 * time.Second}, 1},
		{"clamped at 100", 10 * time.Second, block("12000000", "2x"),
			Progress{Percent: 100, FPS: 48.5, Speed: 2, OutTime: 12 * time.Second}, 1},
		{"out_time fallback", 100 * time.Second, "out_time=00:01:05.500000\nspeed=0.5x\nprogress=end\n",
			Progress{Percent: 65.5, Speed: 0.5, ETA: 69 * time.Second, OutTime: 65500 * time.Millisecond}, 1},
		{"crlf and junk", 10 * time.Second, "garbage\r\nout_time_us=1000000\r\n=\r\nspeed=nanx\r\nfps=-3\r\nprogress=continue\r\n",
			Progress{Percent: 10, OutTime: time.Second}, 1},
		{"no block end yet", 10 * time.Second, "out_time_us=1000000\nspeed=1x\n", Progress{}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr := newProgressTracker(c.duration, nil)
			feed(tr, c.input)
			got, n := tr.Snapshot()
			if got != c.want || n != c.blocks {
				t.Errorf("got %+v (%d blocks), want %+v (%d blocks)", got, n, c.want, c.blocks)
			}
		})
	}
}

// roundETA mirrors the tracker's rounding of ETA to whole seconds.
func (p Progress) roundETA() Progress { p.ETA = p.ETA.Round(time.Second); return p }

func TestProgressTrackerAdvance(t *testing.T) {
	var advances, blocks int
	tr := newProgressTracker(10*time.Second, func(_ Progress, adv bool) {
		blocks++
		if adv {
			advances++
		}
	})
	feed(tr, "out_time_us=1000000\nprogress=continue\nout_time_us=1000000\nprogress=continue\nout_time_us=2000000\nprogress=end\n")
	if blocks != 3 || advances != 2 {
		t.Errorf("blocks=%d advances=%d, want 3 and 2", blocks, advances)
	}
}

func FuzzParseProgress(f *testing.F) {
	f.Add([]byte("out_time_us=2500000\nfps=25\nspeed=1.5x\nprogress=continue\n"), int64(10e9))
	f.Add([]byte("out_time=99:59:59.999999\nspeed=N/A\nprogress=end\r"), int64(1))
	f.Add([]byte("out_time_us=-9223372036854775808\nspeed=1e-320x\nprogress=continue\n"), int64(5e9))
	f.Add([]byte("out_time_us=9223372036854775807\nspeed=+Inf\nfps=NaN\nprogress=x\n"), int64(-1))
	f.Fuzz(func(t *testing.T, data []byte, durNS int64) {
		tr := newProgressTracker(time.Duration(durNS), func(p Progress, _ bool) { checkProgress(t, p) })
		feed(tr, string(data))
		p, _ := tr.Snapshot()
		checkProgress(t, p)
	})
}

func checkProgress(t *testing.T, p Progress) {
	t.Helper()
	bad := func(f float64) bool { return math.IsNaN(f) || math.IsInf(f, 0) || f < 0 }
	if bad(p.Percent) || p.Percent > 100 || bad(p.FPS) || bad(p.Speed) || p.ETA < 0 || p.ETA > maxETA || p.OutTime < 0 {
		t.Fatalf("invalid progress %+v", p)
	}
}

// TestReportProgressThrottle checks the reporter with a fake clock: many
// updates in quick succession produce at most one call per second, the
// first one immediately, and the reporter exits when done closes.
func TestReportProgressThrottle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := newProgressTracker(100*time.Second, nil)
		notify := make(chan struct{}, 1)
		done := make(chan struct{})
		var calls atomic.Int32
		exited := make(chan struct{})
		go func() {
			reportProgress(done, notify, tr, func(Progress) { calls.Add(1) })
			close(exited)
		}()
		poke := func() {
			select {
			case notify <- struct{}{}:
			default:
			}
		}
		// 50 updates over 5 s: one every 100 ms.
		for range 50 {
			feed(tr, "out_time_us=1000000\nprogress=continue\n")
			poke()
			time.Sleep(100 * time.Millisecond)
		}
		synctest.Wait()
		if n := calls.Load(); n < 4 || n > 6 {
			t.Errorf("%d calls in 5 s, want about 5", n)
		}
		close(done)
		synctest.Wait()
		select {
		case <-exited:
		default:
			t.Fatal("reporter did not exit")
		}
	})
}

func TestLineSplitterHandlesFloods(t *testing.T) {
	var lines []string
	sp := newLineSplitter(16, func(b []byte) { lines = append(lines, string(b)) })
	_, _ = sp.Write([]byte("a=1\rb=2\n"))
	_, _ = sp.Write([]byte(strings.Repeat("x", 100))) // overlong: dropped whole
	_, _ = sp.Write([]byte("yyy\nc=3"))
	_, _ = sp.Write([]byte("4\n\n\nd"))
	sp.Flush()
	want := []string{"a=1", "b=2", "c=34", "d"}
	if strings.Join(lines, ",") != strings.Join(want, ",") {
		t.Errorf("lines = %q, want %q", lines, want)
	}
}
