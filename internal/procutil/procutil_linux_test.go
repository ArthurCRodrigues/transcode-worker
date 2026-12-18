package procutil

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// niceOf reads the nice value of one task from /proc/.../stat (field 19).
func niceOf(t *testing.T, statPath string) int {
	t.Helper()
	b, err := os.ReadFile(statPath)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	// The command name (field 2) may contain spaces; fields resume after ')'.
	fields := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	n, err := strconv.Atoi(fields[16]) // fields[0] is field 3 (state)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPriorityAppliedToAllThreads(t *testing.T) {
	own := niceOf(t, "/proc/self/stat")
	for _, c := range []struct {
		prio Priority
		want int
	}{{PriorityLow, 10}, {PriorityIdle, 19}, {PriorityNormal, own}} {
		t.Run(c.prio.String(), func(t *testing.T) {
			p, err := Start(context.Background(), helperCmd("sleep", "nice"), c.prio)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.Kill(); _ = p.Wait() }()
			want := max(c.want, own)           // cannot go below our own nice unprivileged
			time.Sleep(100 * time.Millisecond) // let the Go child spawn its threads
			tasks, err := filepath.Glob("/proc/" + strconv.Itoa(p.PID()) + "/task/*/stat")
			if err != nil || len(tasks) == 0 {
				t.Fatalf("no tasks: %v", err)
			}
			for _, task := range tasks {
				if got := niceOf(t, task); got != want {
					t.Errorf("%s: nice %d, want %d", task, got, want)
				}
			}
		})
	}
}

// TestChildDiesWithParent kills an intermediate process with SIGKILL (no
// chance to clean up) and checks that Pdeathsig takes its child down.
func TestChildDiesWithParent(t *testing.T) {
	parent := helperCmd("parent", "pdeathsig")
	out, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		_ = parent.Process.Kill()
		t.Fatal(err)
	}
	child, _ := strconv.Atoi(strings.TrimSpace(line))
	if !alive(child) {
		t.Fatal("child not running")
	}
	_ = parent.Process.Signal(syscall.SIGKILL)
	_ = parent.Wait()
	waitGone(t, child, "child of killed parent")
}
