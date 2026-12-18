// Package sysstats samples host load and checks that directories (the NAS
// share!) are reachable without ever hanging the caller.
//
// OWNER: agent B. Keep the exported API stable (additions are fine).
package sysstats

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// Monitor samples CPU/RAM. CPU is measured as the delta since the previous
// Sample call, so Sample never sleeps. Safe for concurrent use.
type Monitor struct {
	cpuThr, ramThr float64

	// Injectable sources (tests). cpuTimes returns cumulative total and busy
	// CPU seconds since boot; memPercent returns used RAM in percent.
	cpuTimes   func(context.Context) (total, busy float64, err error)
	memPercent func(context.Context) (float64, error)

	mu         sync.Mutex
	prevTotal  float64
	prevBusy   float64
	havePrev   bool
	lastCPUPct float64
}

// New creates a Monitor; thresholds <= 0 disable that busy check. It takes a
// baseline CPU reading so the first Sample already reports a real value.
func New(busyCPUPercent, busyRAMPercent float64) *Monitor {
	m := &Monitor{
		cpuThr:     busyCPUPercent,
		ramThr:     busyRAMPercent,
		cpuTimes:   systemCPUTimes,
		memPercent: systemMemPercent,
	}
	m.baseline(context.Background())
	return m
}

func (m *Monitor) baseline(ctx context.Context) {
	if total, busy, err := m.cpuTimes(ctx); err == nil {
		m.prevTotal, m.prevBusy, m.havePrev = total, busy, true
	}
}

// Sample returns current load and whether it is above the busy thresholds.
// CPU is the whole-machine utilisation since the previous call (0 on the very
// first reading if no baseline could be taken). On a partial failure the
// fields that could be read are filled in and the error says what failed.
func (m *Monitor) Sample(ctx context.Context) (protocol.HardwareStats, error) {
	var st protocol.HardwareStats
	var errs []error

	total, busy, cerr := m.cpuTimes(ctx)
	ram, merr := m.memPercent(ctx)

	m.mu.Lock()
	if cerr != nil {
		errs = append(errs, fmt.Errorf("cpu: %w", cerr))
		st.CPUPercent = m.lastCPUPct
	} else {
		if m.havePrev {
			dt, db := total-m.prevTotal, busy-m.prevBusy
			// dt <= 0: called again within one clock tick, or the counters
			// went backwards (suspend/resume quirks): keep the last value.
			if dt > 0 {
				m.lastCPUPct = clampPct(db / dt * 100)
			}
		}
		m.prevTotal, m.prevBusy, m.havePrev = total, busy, true
		st.CPUPercent = m.lastCPUPct
	}
	m.mu.Unlock()

	if merr != nil {
		errs = append(errs, fmt.Errorf("memory: %w", merr))
	} else {
		st.RAMPercent = clampPct(ram)
	}
	st.IsBusy = (m.cpuThr > 0 && st.CPUPercent > m.cpuThr) || (m.ramThr > 0 && st.RAMPercent > m.ramThr)
	return st, errors.Join(errs...)
}

func clampPct(v float64) float64 {
	switch {
	case math.IsNaN(v) || v < 0:
		return 0
	case v > 100:
		return 100
	}
	return v
}

func systemCPUTimes(ctx context.Context) (total, busy float64, err error) {
	ts, err := cpu.TimesWithContext(ctx, false)
	if err != nil {
		return 0, 0, err
	}
	if len(ts) == 0 {
		return 0, 0, errors.New("no CPU times reported")
	}
	t := ts[0]
	// (TimesStat.Total is deprecated; sum the fields ourselves. Guest time is
	// already included in user/nice on Linux, so it is not added separately.)
	total = t.User + t.System + t.Idle + t.Nice + t.Iowait + t.Irq + t.Softirq + t.Steal
	if runtime.GOOS != "linux" {
		total += t.Guest + t.GuestNice
	}
	return total, total - t.Idle - t.Iowait, nil
}

func systemMemPercent(ctx context.Context) (float64, error) {
	vm, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return 0, err
	}
	return vm.UsedPercent, nil
}

// HostInfo is static host information.
type HostInfo struct {
	Hostname   string
	CPUCores   int
	RAMTotalMB uint64
}

// Host returns static host info (best effort; zero values on failure).
func Host(ctx context.Context) HostInfo {
	h := HostInfo{CPUCores: runtime.NumCPU()}
	if name, err := os.Hostname(); err == nil {
		h.Hostname = strings.TrimSpace(name)
	}
	if vm, err := mem.VirtualMemoryWithContext(ctx); err == nil {
		h.RAMTotalMB = vm.Total / (1 << 20)
	}
	return h
}

// DiskFreeBytes returns free bytes available to this user on the volume holding path.
// A path that does not exist yet (e.g. a temp dir not created yet) is measured
// at its nearest existing parent. Only call it on local paths: on a hung
// network mount the underlying statfs can block.
func DiskFreeBytes(path string) (uint64, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	for {
		_, err := os.Stat(p)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return 0, fmt.Errorf("disk free: no existing parent of %s", path)
		}
		p = parent
	}
	free, err := diskFree(p)
	if err != nil {
		return 0, fmt.Errorf("disk free %s: %w", p, err)
	}
	return free, nil
}
