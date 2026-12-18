// Package procutil starts child processes (ffmpeg) so that they:
//   - run at a lower priority, keeping the family PC responsive;
//   - die with the worker (Linux: Pdeathsig; Windows: Job Object with
//     KILL_ON_JOB_CLOSE; elsewhere: own process group, reaped on next start);
//   - can be killed as a whole tree on cancellation.
//
// OWNER: agent A. Keep the exported API stable (additions are fine).
// Per-OS code lives in build-tagged files (procutil_linux.go, procutil_windows.go, ...).
package procutil

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/shirou/gopsutil/v4/process"
)

// Priority is the scheduling class for child processes.
type Priority int

const (
	PriorityLow    Priority = iota // nice 10 / BELOW_NORMAL_PRIORITY_CLASS (default)
	PriorityIdle                   // nice 19 / IDLE_PRIORITY_CLASS
	PriorityNormal                 // unchanged
)

// String returns the config spelling of p.
func (p Priority) String() string {
	switch p {
	case PriorityLow:
		return "low"
	case PriorityIdle:
		return "idle"
	case PriorityNormal:
		return "normal"
	}
	return fmt.Sprintf("Priority(%d)", int(p))
}

// ParsePriority parses "low" | "idle" | "normal" ("" = low), case-insensitively.
func ParsePriority(s string) (Priority, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "low":
		return PriorityLow, nil
	case "idle":
		return PriorityIdle, nil
	case "normal":
		return PriorityNormal, nil
	}
	return PriorityLow, fmt.Errorf("invalid priority %q: want low, idle or normal", s)
}

// niceValue is the unix nice level for p (0 = leave unchanged).
func niceValue(p Priority) int {
	switch p {
	case PriorityLow:
		return 10
	case PriorityIdle:
		return 19
	}
	return 0
}

// Process is a started child. Always call Wait: it reaps the child and
// releases the context watcher and any OS handles.
type Process struct {
	cmd  *exec.Cmd
	pid  int
	stop func() bool // unregisters the context watcher

	waitOnce sync.Once
	waitErr  error

	mu     sync.Mutex // guards exited and sys against Kill/Wait races
	exited bool       // the child can no longer be signalled safely
	sys    sysState   //nolint:unused // per-OS state: only the Windows job object handle uses it
}

// Start starts cmd (which must not have been started) with prio, ties its
// lifetime to the worker, and kills the whole process tree when ctx is done.
// Do not use exec.CommandContext with it.
//
// Any SysProcAttr already set on cmd is kept; Start only adds the fields it
// needs (process group / pdeathsig on unix, creation flags on Windows).
func Start(ctx context.Context, cmd *exec.Cmd, prio Priority) (*Process, error) {
	if cmd == nil {
		return nil, errors.New("procutil: nil command")
	}
	if cmd.Process != nil {
		return nil, errors.New("procutil: command already started")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prepare(cmd, prio)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &Process{cmd: cmd, pid: cmd.Process.Pid}
	p.afterStart(prio)
	// AfterFunc runs immediately if ctx is already done, so there is no
	// window in which a cancellation is missed.
	p.stop = context.AfterFunc(ctx, func() { _ = p.Kill() })
	return p, nil
}

// PID of the child.
func (p *Process) PID() int { return p.pid }

// Wait waits for exit and releases OS resources (job handles). It is safe to
// call more than once and concurrently; every call returns the same result.
func (p *Process) Wait() error {
	p.waitOnce.Do(func() {
		// On Linux, block until the child is a zombie without reaping it: its
		// PID (and process group ID) cannot be reused until it is reaped, so
		// marking it exited here closes the Kill-after-reap race.
		if blockUntilExited(p.pid) {
			p.markExited()
		}
		p.waitErr = p.cmd.Wait()
		p.markExited()
		p.stop()
		p.mu.Lock()
		p.release()
		p.mu.Unlock()
	})
	return p.waitErr
}

func (p *Process) markExited() {
	p.mu.Lock()
	p.exited = true
	p.mu.Unlock()
}

// Kill kills the whole process tree now. It is a no-op once the child has
// exited, so it is always safe to call, including after Wait.
func (p *Process) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.exited {
		return nil
	}
	return p.killTree()
}

// KillOrphan kills pid only if it is still running AND its command line
// contains marker (e.g. the job's scratch dir), guarding against PID reuse.
// When pid leads its own process group (as children started by Start do on
// unix) the whole group is killed; on Windows its descendants are killed too.
// Returns whether a process was killed.
func KillOrphan(pid int, marker string) (bool, error) {
	if pid <= 0 || pid > math.MaxInt32 {
		return false, fmt.Errorf("procutil: invalid pid %d", pid)
	}
	if marker == "" {
		return false, errors.New("procutil: empty marker would match any process")
	}
	if pid == os.Getpid() {
		return false, nil
	}
	proc, err := process.NewProcess(int32(pid))
	if err != nil {
		if errors.Is(err, process.ErrorProcessNotRunning) {
			return false, nil
		}
		return false, err
	}
	cmdline, err := proc.Cmdline()
	if err != nil {
		if running, rerr := proc.IsRunning(); rerr == nil && !running {
			return false, nil // exited in the meantime
		}
		return false, fmt.Errorf("procutil: read command line of %d: %w", pid, err)
	}
	if !strings.Contains(cmdline, marker) {
		return false, nil
	}
	return killOrphanTree(proc)
}
