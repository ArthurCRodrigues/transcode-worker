//go:build windows

package keepawake

import (
	"runtime"

	"golang.org/x/sys/windows"
)

var procSetThreadExecutionState = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadExecutionState")

const (
	esSystemRequired = 0x00000001
	esContinuous     = 0x80000000
)

// The execution state belongs to the calling OS thread, and goroutines hop
// between threads, so hold it from one goroutine locked to its thread.
func acquire(string) func() {
	if procSetThreadExecutionState.Find() != nil {
		return noop
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread() // never unlocked: the thread is discarded with the goroutine
		if r, _, _ := procSetThreadExecutionState.Call(uintptr(esContinuous | esSystemRequired)); r == 0 {
			return
		}
		<-stop
		procSetThreadExecutionState.Call(uintptr(esContinuous))
	}()
	return func() {
		close(stop)
		<-done
	}
}
