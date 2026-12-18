package backoff

import (
	"context"
	"testing"
	"time"
)

func TestNextGrowsAndCaps(t *testing.T) {
	b := &Backoff{Min: 100 * time.Millisecond, Max: time.Second, Rand: func() float64 { return 0.999999 }}
	want := []time.Duration{100, 200, 400, 800, 1000, 1000}
	for i, w := range want {
		got := b.Next()
		w *= time.Millisecond
		if got > w || got < w-time.Millisecond {
			t.Fatalf("attempt %d: got %v want ~%v", i, got, w)
		}
	}
	b.Reset()
	if got := b.Next(); got > 100*time.Millisecond {
		t.Fatalf("after reset: got %v", got)
	}
}

func TestNextFloor(t *testing.T) {
	b := &Backoff{Min: 100 * time.Millisecond, Max: time.Second, Rand: func() float64 { return 0 }}
	for i := 0; i < 10; i++ {
		if got := b.Next(); got != 50*time.Millisecond {
			t.Fatalf("floor: got %v", got)
		}
	}
}

func TestSleepCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Sleep(ctx, time.Hour); err == nil {
		t.Fatal("expected ctx error")
	}
}

func TestJitterBounds(t *testing.T) {
	for i := 0; i < 1000; i++ {
		got := Jitter(time.Second, 0.1)
		if got < 900*time.Millisecond || got > 1100*time.Millisecond {
			t.Fatalf("out of bounds: %v", got)
		}
	}
}
