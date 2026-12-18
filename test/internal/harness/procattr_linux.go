package harness

import (
	"os/exec"
	"syscall"
)

// setProcAttrs makes workers die with the test process, so an interrupted
// test run never leaves workers behind.
func setProcAttrs(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
