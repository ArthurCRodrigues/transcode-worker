// Package keepawake asks the operating system not to suspend the computer
// while a job runs, so a two-hour encode on a family laptop is not cut short
// by its sleep timer. It is only held while transcoding, never while idle,
// and it is always best effort: if the OS refuses, the job just runs.
//
//   - Windows: SetThreadExecutionState(ES_SYSTEM_REQUIRED) on a dedicated thread.
//   - macOS:   `caffeinate -i -w <worker pid>` (exits by itself if the worker dies).
//   - Linux:   `systemd-inhibit --what=sleep:idle` (killed with the worker via procutil).
//   - Others:  no-op.
package keepawake

import "sync"

// Acquire prevents idle sleep until the returned release function is called.
// release is safe to call more than once.
func Acquire(reason string) (release func()) {
	r := acquire(reason)
	var once sync.Once
	return func() { once.Do(r) }
}

func noop() {}
