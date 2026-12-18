//go:build unix && !linux

package procutil

import (
	"os/exec"
	"syscall"
)

// prepare puts the child in its own process group so the whole tree can be
// killed. These systems have no Pdeathsig: a child orphaned by a worker crash
// is found and killed by the agent's crash recovery (KillOrphan) on restart.
func prepare(cmd *exec.Cmd, _ Priority) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.SysProcAttr.Pgid = 0
}

// blockUntilExited is not available here; Wait marks the child exited only
// after it has been reaped. A Kill racing with the reap could in theory hit a
// recycled process group in the microseconds in between; PIDs are allocated
// sequentially, so that would need a full PID wrap-around in that window.
func blockUntilExited(int) bool { return false }
