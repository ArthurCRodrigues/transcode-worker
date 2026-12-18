//go:build !linux

package harness

import "os/exec"

func setProcAttrs(*exec.Cmd) {}
