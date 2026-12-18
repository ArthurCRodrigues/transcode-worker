package main

import (
	"os/exec"
	"syscall"
)

// childAttrs makes the real ffmpeg die with the shim (the worker sets the same
// on the shim), so killing the worker never leaves an orphan encoder.
func childAttrs(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
