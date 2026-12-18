//go:build windows

package harness

import (
	"errors"
	"os"
)

// CanTerminate reports whether graceful termination (SIGTERM) is supported.
const CanTerminate = false

func terminate(*os.Process) error { return errors.ErrUnsupported }
