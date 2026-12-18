//go:build linux || darwin

package keepawake

import (
	"context"
	"os/exec"

	"github.com/ArthurCRodrigues/transcode-worker/internal/procutil"
)

// holdWith runs a helper process for as long as the inhibition should last.
func holdWith(name string, args ...string) func() {
	path, err := exec.LookPath(name)
	if err != nil {
		return noop
	}
	ctx, cancel := context.WithCancel(context.Background())
	p, err := procutil.Start(ctx, exec.Command(path, args...), procutil.PriorityNormal)
	if err != nil {
		cancel()
		return noop
	}
	exited := make(chan struct{})
	go func() {
		_ = p.Wait() // reap promptly even if the helper gives up early
		close(exited)
	}()
	return func() {
		cancel()
		<-exited
	}
}
