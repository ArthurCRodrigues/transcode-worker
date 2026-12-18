package keepawake

import (
	"testing"
	"time"
)

func TestAcquireReleaseIsSafe(t *testing.T) {
	release := Acquire("unit test")
	done := make(chan struct{})
	go func() {
		release()
		release() // idempotent
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("release hung")
	}
}
