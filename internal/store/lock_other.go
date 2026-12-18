//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris || windows)

package store

import "os"

// No portable advisory lock on this platform (e.g. plan9, wasm): the instance
// lock is a no-op and running two workers on one state directory is up to the user.
func lockFile(*os.File) error   { return nil }
func unlockFile(*os.File) error { return nil }
