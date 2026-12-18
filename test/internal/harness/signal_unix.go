//go:build unix

package harness

import (
	"os"
	"syscall"
)

// CanTerminate reports whether graceful termination (SIGTERM) is supported.
const CanTerminate = true

func terminate(p *os.Process) error { return p.Signal(syscall.SIGTERM) }
