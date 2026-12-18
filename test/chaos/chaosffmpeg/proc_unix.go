//go:build unix

package main

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

var termSignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM}

// passthrough replaces this process with the real ffmpeg: same PID, same
// signals, same parent-death signal, zero overhead.
func passthrough(real string, args []string) int {
	err := syscall.Exec(real, append([]string{real}, args...), os.Environ())
	fmt.Fprintln(os.Stderr, "chaosffmpeg: exec real ffmpeg:", err)
	return runChild(real, args)
}

// freeze stops the child without killing it: a stuck encoder.
func freeze(p *os.Process) { _ = p.Signal(syscall.SIGSTOP) }

// watchParent calls kill and exits when our parent (the worker) dies, so a
// shim whose worker was SIGKILLed never lingers as an orphan.
func watchParent(kill func()) {
	ppid := os.Getppid()
	for {
		time.Sleep(200 * time.Millisecond)
		if os.Getppid() != ppid {
			kill()
			os.Exit(1)
		}
	}
}
