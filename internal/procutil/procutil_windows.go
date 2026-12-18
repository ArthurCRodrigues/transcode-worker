//go:build windows

package procutil

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/windows"
)

// sysState holds the Job Object the child was assigned to (0 if none).
type sysState struct {
	job windows.Handle
}

// prepare sets the priority class and CREATE_NO_WINDOW: no console window
// pops up on the family PC, and a Ctrl+C in the worker's console is not
// delivered to ffmpeg directly (the worker stops it itself).
func prepare(cmd *exec.Cmd, prio Priority) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	flags := uint32(windows.CREATE_NO_WINDOW)
	switch prio {
	case PriorityLow:
		flags |= windows.BELOW_NORMAL_PRIORITY_CLASS
	case PriorityIdle:
		flags |= windows.IDLE_PRIORITY_CLASS
	}
	cmd.SysProcAttr.CreationFlags |= flags
}

// afterStart assigns the child to a Job Object with KILL_ON_JOB_CLOSE: the
// kernel kills the child (and its descendants, which inherit the job) when
// the last handle to the job closes, which includes the worker crashing.
//
// The child runs for a moment before it is assigned; ffmpeg does not spawn
// processes at startup, so nothing escapes the job in practice. If the job
// cannot be created or assigned (very old Windows with the worker already in
// a non-nestable job) the child is still killed directly on cancellation.
func (p *Process) afterStart(Priority) {
	job, err := newKillOnCloseJob()
	if err != nil {
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(p.pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	defer windows.CloseHandle(h)
	if err := windows.AssignProcessToJobObject(job, h); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	p.sys.job = job
}

func newKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// killTree terminates every process in the job, falling back to the child
// alone. Called with p.mu held.
func (p *Process) killTree() error {
	if p.sys.job != 0 {
		if err := windows.TerminateJobObject(p.sys.job, 1); err == nil {
			return nil
		}
	}
	if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

// blockUntilExited is unnecessary on Windows: process handles keep PIDs from
// being reused, and the job handle stays valid until release.
func blockUntilExited(int) bool { return false }

// release closes the job handle; KILL_ON_JOB_CLOSE then also kills anything
// the child left running. Called with p.mu held.
func (p *Process) release() {
	if p.sys.job != 0 {
		_ = windows.CloseHandle(p.sys.job)
		p.sys.job = 0
	}
}

// killOrphanTree kills proc's descendants, then proc. (Orphans are rare on
// Windows: the job object normally takes ffmpeg down with the worker.)
func killOrphanTree(proc *process.Process) (bool, error) {
	killDescendants(proc, 0)
	if err := proc.Kill(); err != nil {
		if running, rerr := proc.IsRunning(); rerr == nil && !running {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func killDescendants(proc *process.Process, depth int) {
	if depth > 8 { // ffmpeg trees are flat; this only bounds pathological cases
		return
	}
	kids, err := proc.Children()
	if err != nil {
		return
	}
	for _, k := range kids {
		killDescendants(k, depth+1)
		_ = k.Kill()
	}
}
