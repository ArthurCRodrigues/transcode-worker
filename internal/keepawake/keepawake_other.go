//go:build !windows && !linux && !darwin

package keepawake

func acquire(string) func() { return noop }
