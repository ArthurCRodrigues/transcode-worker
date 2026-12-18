//go:build !linux

package main

import "os/exec"

func childAttrs(*exec.Cmd) {}
