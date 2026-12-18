//go:build darwin

package keepawake

import (
	"os"
	"strconv"
)

func acquire(string) func() {
	// -i: prevent idle sleep; -w: exit when the worker exits, whatever happens.
	return holdWith("caffeinate", "-i", "-w", strconv.Itoa(os.Getpid()))
}
