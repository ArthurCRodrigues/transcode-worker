package sysstats

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// fakeSources feeds a Monitor scripted readings.
type fakeSources struct {
	total, busy float64
	cpuErr      error
	ram         float64
	memErr      error
}

func (f *fakeSources) monitor(cpuThr, ramThr float64, baseline bool) *Monitor {
	m := &Monitor{
		cpuThr: cpuThr, ramThr: ramThr,
		cpuTimes:   func(context.Context) (float64, float64, error) { return f.total, f.busy, f.cpuErr },
		memPercent: func(context.Context) (float64, error) { return f.ram, f.memErr },
	}
	if baseline {
		m.baseline(context.Background())
	}
	return m
}

func TestSampleComputesDeltaAndBusy(t *testing.T) {
	f := &fakeSources{total: 1000, busy: 100, ram: 40}
	m := f.monitor(80, 90, true)
	ctx := context.Background()

	f.total, f.busy = 1100, 150 // 50 busy of 100 elapsed
	st, err := m.Sample(ctx)
	if err != nil || st.CPUPercent != 50 || st.RAMPercent != 40 || st.IsBusy {
		t.Fatalf("got %+v %v", st, err)
	}
	f.total, f.busy = 1200, 240 // 90%
	if st, _ = m.Sample(ctx); st.CPUPercent != 90 || !st.IsBusy {
		t.Fatalf("cpu busy: %+v", st)
	}
	f.total, f.busy, f.ram = 1300, 250, 95 // cpu 10%, ram 95%
	if st, _ = m.Sample(ctx); st.CPUPercent != 10 || !st.IsBusy {
		t.Fatalf("ram busy: %+v", st)
	}
	// Same reading again (within one tick): keep the last value, don't divide by zero.
	if st, _ = m.Sample(ctx); st.CPUPercent != 10 {
		t.Fatalf("dt=0: %+v", st)
	}
	// Counters going backwards (resume from suspend): no garbage.
	f.total, f.busy = 10, 5
	if st, _ = m.Sample(ctx); st.CPUPercent != 10 {
		t.Fatalf("backwards: %+v", st)
	}
	f.total, f.busy = 20, 20 // 15 busy over 10 total is impossible: clamp to 100
	if st, _ = m.Sample(ctx); st.CPUPercent != 100 {
		t.Fatalf("clamp: %+v", st)
	}
}

func TestSampleThresholdsDisabled(t *testing.T) {
	f := &fakeSources{total: 0, busy: 0, ram: 99}
	m := f.monitor(0, 0, true)
	f.total, f.busy = 100, 100
	if st, _ := m.Sample(context.Background()); st.IsBusy || st.CPUPercent != 100 || st.RAMPercent != 99 {
		t.Fatalf("thresholds <= 0 must disable: %+v", st)
	}
}

func TestSampleFirstCallWithoutBaseline(t *testing.T) {
	f := &fakeSources{total: 5000, busy: 4900, ram: 10}
	m := f.monitor(50, 90, false)
	st, err := m.Sample(context.Background())
	if err != nil || st.CPUPercent != 0 || st.IsBusy {
		t.Fatalf("first sample must report 0, not since-boot average: %+v %v", st, err)
	}
}

func TestSamplePartialFailures(t *testing.T) {
	f := &fakeSources{total: 100, busy: 50, ram: 30}
	m := f.monitor(80, 90, true)
	f.total, f.busy = 200, 120
	m.Sample(context.Background()) // 70%

	f.cpuErr = errors.New("boom")
	st, err := m.Sample(context.Background())
	if err == nil || !strings.Contains(err.Error(), "cpu") || st.CPUPercent != 70 || st.RAMPercent != 30 {
		t.Fatalf("cpu failure: %+v %v", st, err)
	}
	f.cpuErr, f.memErr = nil, errors.New("no meminfo")
	st, err = m.Sample(context.Background())
	if err == nil || !strings.Contains(err.Error(), "memory") || st.RAMPercent != 0 {
		t.Fatalf("mem failure: %+v %v", st, err)
	}
	f.memErr, f.ram = nil, math.NaN()
	if st, _ = m.Sample(context.Background()); st.RAMPercent != 0 {
		t.Fatalf("NaN must be sanitised: %+v", st)
	}
}

func TestSampleRealHost(t *testing.T) {
	m := New(85, 90)
	ctx := context.Background()
	for range 3 {
		st, err := m.Sample(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if st.CPUPercent < 0 || st.CPUPercent > 100 || st.RAMPercent <= 0 || st.RAMPercent > 100 {
			t.Fatalf("out of range: %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Concurrent use is race-free.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); m.Sample(ctx) }()
	}
	wg.Wait()
}

func TestHost(t *testing.T) {
	h := Host(context.Background())
	if h.CPUCores < 1 || h.RAMTotalMB == 0 || h.Hostname == "" {
		t.Fatalf("%+v", h)
	}
}

func TestDiskFreeBytes(t *testing.T) {
	dir := t.TempDir()
	free, err := DiskFreeBytes(dir)
	if err != nil || free == 0 {
		t.Fatalf("%d %v", free, err)
	}
	free2, err := DiskFreeBytes(filepath.Join(dir, "not", "created", "yet"))
	if err != nil || free2 == 0 {
		t.Fatalf("missing path should use the nearest parent: %d %v", free2, err)
	}
}

func TestCheckDirReal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := CheckDir(ctx, dir, false, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := CheckDir(ctx, dir, true, time.Second); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("probe file left behind: %v", entries)
	}

	err := CheckDir(ctx, filepath.Join(dir, "missing"), false, time.Second)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing dir: %v", err)
	}
	file := filepath.Join(dir, "file")
	os.WriteFile(file, []byte("x"), 0o600)
	if err := CheckDir(ctx, file, false, time.Second); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("file: %v", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	release := make(chan struct{})
	defer close(release)
	c := newChecker(func(string, bool) error { <-release; return nil })
	if err := c.check(canceled, dir, false, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx: %v", err)
	}
}

func TestCheckDirReadOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permission bits are not enforced on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores permission bits")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if err := CheckDir(context.Background(), dir, false, time.Second); err != nil {
		t.Fatalf("read check on a read-only dir must pass: %v", err)
	}
	err := CheckDir(context.Background(), dir, true, time.Second)
	if err == nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("write check on a read-only dir: %v", err)
	}
}

// A probe stuck in the kernel (stale NFS) must not block callers past the
// timeout, and repeated checks must not pile up goroutines.
func TestCheckDirHungMount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		c := newChecker(func(string, bool) error {
			calls.Add(1)
			<-release
			return nil
		})
		ctx := context.Background()

		start := time.Now()
		err := c.check(ctx, "/mnt/nas", true, 3*time.Second)
		if !errors.Is(err, ErrTimeout) || time.Since(start) != 3*time.Second {
			t.Fatalf("first check: %v after %v", err, time.Since(start))
		}
		// Every later check fails fast while the probe is stuck: no new goroutines.
		for range 50 {
			start = time.Now()
			if err := c.check(ctx, "/mnt/nas/", true, 3*time.Second); !errors.Is(err, ErrTimeout) || time.Since(start) != 0 {
				t.Fatalf("follow-up check: %v after %v", err, time.Since(start))
			}
			time.Sleep(5 * time.Second)
		}
		if n := calls.Load(); n != 1 {
			t.Fatalf("%d probes started, want 1", n)
		}
		// A different kind of check on the same dir is tracked separately (bounded: 2 per dir).
		if err := c.check(ctx, "/mnt/nas", false, time.Second); !errors.Is(err, ErrTimeout) {
			t.Fatal(err)
		}
		if n := calls.Load(); n != 2 {
			t.Fatalf("%d probes, want 2", n)
		}

		// The mount recovers: the stuck probes finish and the next check runs a fresh one.
		close(release)
		synctest.Wait()
		if err := c.check(ctx, "/mnt/nas", true, 3*time.Second); err != nil {
			t.Fatalf("after recovery: %v", err)
		}
		if n := calls.Load(); n != 3 {
			t.Fatalf("%d probes, want 3", n)
		}
	})
}

// Concurrent callers share one in-flight probe instead of starting their own.
func TestCheckDirConcurrentCallersShareProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		c := newChecker(func(string, bool) error {
			calls.Add(1)
			<-release
			return errors.New("permission denied")
		})
		var wg sync.WaitGroup
		errs := make(chan error, 5)
		for range 5 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- c.check(context.Background(), "/mnt/nas", true, time.Minute)
			}()
		}
		synctest.Wait()
		time.Sleep(time.Second)
		close(release)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err == nil || !strings.Contains(err.Error(), "permission denied") {
				t.Fatalf("got %v", err)
			}
		}
		if n := calls.Load(); n != 1 {
			t.Fatalf("%d probes, want 1", n)
		}
	})
}

// BenchmarkSample measures the cost of one load sample (runs every sync interval).
func BenchmarkSample(b *testing.B) {
	m := New(85, 90)
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		m.Sample(ctx)
	}
}
