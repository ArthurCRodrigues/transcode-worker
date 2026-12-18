//go:build linux

package procutil

import (
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// prepare puts the child in its own process group (so the whole tree can be
// killed, and a Ctrl+C in the worker's terminal does not reach ffmpeg
// directly) and asks the kernel to SIGKILL it if the worker dies.
//
// Pdeathsig fires when the *thread* that forked the child exits. The Go
// runtime only terminates threads whose goroutine exits while locked with
// runtime.LockOSThread, so Start must not be called from such a goroutine.
func prepare(cmd *exec.Cmd, _ Priority) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.SysProcAttr.Pgid = 0
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
}

// blockUntilExited waits until pid has exited without reaping it (WNOWAIT),
// so its PID and process group ID stay reserved until cmd.Wait reaps it.
// While the group ID is still reserved it also SIGKILLs anything the child
// left behind in its group (the zombie leader itself is unaffected), which
// mirrors KILL_ON_JOB_CLOSE on Windows.
// Returns false if waiting failed and the caller must not rely on it.
func blockUntilExited(pid int) bool {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err == nil {
			_ = unix.Kill(-pid, unix.SIGKILL)
			return true
		}
		if !errors.Is(err, unix.EINTR) {
			return false
		}
	}
}
