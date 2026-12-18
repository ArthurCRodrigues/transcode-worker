//go:build unix

package procutil

import (
	"errors"
	"os"

	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/unix"
)

// sysState is empty on unix: the process group ID equals the child's PID.
type sysState struct{} //nolint:unused // see Process.sys

// afterStart lowers the priority of the child's whole process group. On
// Linux nice is per thread and PRIO_PROCESS only changes the main thread,
// whereas PRIO_PGRP walks every thread of every process in the group, so any
// threads ffmpeg has already spawned are covered; later ones inherit it.
// Errors are ignored: an unprivileged worker that is itself niced above the
// target simply keeps its (lower) priority.
func (p *Process) afterStart(prio Priority) {
	if n := niceValue(prio); n != 0 {
		_ = unix.Setpriority(unix.PRIO_PGRP, p.pid, n)
	}
}

// killTree SIGKILLs the child's process group (the child and anything it
// spawned). Called with p.mu held and only before the child was reaped.
func (p *Process) killTree() error {
	if err := unix.Kill(-p.pid, unix.SIGKILL); err == nil {
		return nil
	}
	// No such group (Setpgid did not take effect?): kill the child itself.
	if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

// release has nothing to free on unix.
func (p *Process) release() {}

// killOrphanTree kills proc's process group when proc leads it (children
// started by Start do), otherwise just proc: an orphan started some other way
// may share a group with unrelated processes, even with this worker.
func killOrphanTree(proc *process.Process) (bool, error) {
	pid := int(proc.Pid)
	target := pid
	if pgid, err := unix.Getpgid(pid); err == nil && pgid == pid {
		target = -pid
	}
	if err := unix.Kill(target, unix.SIGKILL); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
