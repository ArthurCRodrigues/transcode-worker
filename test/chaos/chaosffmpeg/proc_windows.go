//go:build windows

package main

import (
	"os"
	"time"
)

var termSignals = []os.Signal{os.Interrupt}

func passthrough(real string, args []string) int { return runChild(real, args) }

// freeze is a no-op on Windows: the child keeps running but its progress is
// no longer forwarded, which looks the same to the worker.
func freeze(*os.Process) {}

// watchParent: Windows has no reparenting to observe; the worker's Job
// Object kills the whole tree when it dies.
func watchParent(func()) {
	for {
		time.Sleep(time.Hour)
	}
}
