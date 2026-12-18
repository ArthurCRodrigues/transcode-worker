//go:build !unix && !windows

package procutil

import (
	"errors"
	"os"
	"os/exec"

	"github.com/shirou/gopsutil/v4/process"
)

// Fallback for platforms without process groups or job objects: priorities
// are not changed and only the direct child is killed.

type sysState struct{}

func prepare(*exec.Cmd, Priority) {}

func (p *Process) afterStart(Priority) {}

func (p *Process) killTree() error {
	if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

func blockUntilExited(int) bool { return false }

func (p *Process) release() {}

func killOrphanTree(proc *process.Process) (bool, error) {
	if err := proc.Kill(); err != nil {
		return false, err
	}
	return true, nil
}
