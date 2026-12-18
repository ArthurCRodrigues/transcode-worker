package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
)

// runChild runs the real ffmpeg as a child with inherited stdio, forwarding
// termination signals, and returns its exit code.
func runChild(real string, args []string) int {
	cmd := exec.Command(real, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	childAttrs(cmd)
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "chaosffmpeg:", err)
		return 127
	}
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, termSignals...)
	go func() {
		for s := range sigs {
			_ = cmd.Process.Signal(s)
		}
	}()
	go watchParent(func() { _ = cmd.Process.Kill() })
	err := cmd.Wait()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		return ee.ExitCode()
	default:
		return 1
	}
}
