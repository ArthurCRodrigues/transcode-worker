package procutil

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// The test binary re-executes itself as the child process, so the tests do
// not depend on sleep(1) or any other tool and run unchanged on every OS.
const helperEnv = "PROCUTIL_TEST_HELPER"

func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "":
		os.Exit(m.Run())
	case "sleep":
		time.Sleep(time.Minute)
		os.Exit(0)
	case "exit3":
		os.Exit(3)
	case "spawn":
		// Start a grandchild (a plain exec, like ffmpeg spawning a helper),
		// report its PID, then sleep.
		gc := helperCmd("sleep", "grandchild")
		if err := gc.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(gc.Process.Pid)
		time.Sleep(time.Minute)
		os.Exit(0)
	case "parent":
		// Start a child through procutil, report its PID, then sleep until
		// the test kills us (Linux die-with-parent test).
		c := helperCmd("sleep", "child-of-parent")
		p, err := Start(context.Background(), c, PriorityLow)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(p.PID())
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	fmt.Fprintln(os.Stderr, "unknown helper mode")
	os.Exit(2)
}

// helperCmd returns a command that re-runs the test binary in helper mode.
// marker ends up in the child's command line (for KillOrphan tests).
func helperCmd(mode, marker string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^$", "marker="+marker)
	cmd.Env = append(os.Environ(), helperEnv+"="+mode)
	return cmd
}

// alive reports whether pid is a running, non-zombie process.
func alive(pid int) bool {
	p, err := process.NewProcess(int32(pid))
	if err != nil {
		return false
	}
	if st, err := p.Status(); err == nil && slices.Contains(st, process.Zombie) {
		return false
	}
	ok, err := p.IsRunning()
	return err == nil && ok
}

func waitGone(t *testing.T, pid int, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for alive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("%s (pid %d) still running", what, pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitTimeout runs p.Wait with a deadline so a broken kill fails the test
// instead of hanging it.
func waitTimeout(t *testing.T, p *Process, d time.Duration) error {
	t.Helper()
	ch := make(chan error, 1)
	go func() { ch <- p.Wait() }()
	select {
	case err := <-ch:
		return err
	case <-time.After(d):
		_ = p.cmd.Process.Kill()
		t.Fatalf("Wait did not return within %v", d)
		return nil
	}
}

// startSpawner starts the "spawn" helper and returns it with its grandchild PID.
func startSpawner(t *testing.T, ctx context.Context, marker string) (*Process, int) {
	t.Helper()
	cmd := helperCmd("spawn", marker)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	p, err := Start(ctx, cmd, PriorityLow)
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		_ = p.Kill()
		_ = p.Wait()
		t.Fatalf("read grandchild pid: %v", err)
	}
	gc, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("bad grandchild pid %q", line)
	}
	return p, gc
}

func TestParsePriority(t *testing.T) {
	cases := []struct {
		in   string
		want Priority
		ok   bool
	}{
		{"", PriorityLow, true},
		{"low", PriorityLow, true},
		{" LOW ", PriorityLow, true},
		{"idle", PriorityIdle, true},
		{"Normal", PriorityNormal, true},
		{"high", PriorityLow, false},
		{"10", PriorityLow, false},
	}
	for _, c := range cases {
		got, err := ParsePriority(c.in)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("ParsePriority(%q) = %v, %v; want %v, ok=%v", c.in, got, err, c.want, c.ok)
		}
		if c.ok && got.String() == "" {
			t.Errorf("empty String for %v", got)
		}
	}
}

func TestCancelKillsWholeTree(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p, gc := startSpawner(t, ctx, "tree")
	if !alive(p.PID()) || !alive(gc) {
		t.Fatal("child or grandchild not running")
	}
	start := time.Now()
	cancel()
	if err := waitTimeout(t, p, 5*time.Second); err == nil {
		t.Fatal("Wait returned nil for a killed process")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("kill took %v", d)
	}
	waitGone(t, p.PID(), "child")
	waitGone(t, gc, "grandchild")
}

func TestStartWithDoneContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cmd := helperCmd("sleep", "x")
	if _, err := Start(ctx, cmd, PriorityLow); err == nil {
		t.Fatal("expected error for a cancelled context")
	}
	if cmd.Process != nil {
		t.Fatal("process was started despite the cancelled context")
	}
}

func TestStartRejectsStartedCommand(t *testing.T) {
	cmd := helperCmd("sleep", "x")
	p, err := Start(context.Background(), cmd, PriorityNormal)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Kill(); _ = p.Wait() }()
	if _, err := Start(context.Background(), cmd, PriorityNormal); err == nil {
		t.Fatal("expected error when starting a command twice")
	}
	if _, err := Start(context.Background(), nil, PriorityNormal); err == nil {
		t.Fatal("expected error for nil command")
	}
}

func TestKillAndWaitAreIdempotent(t *testing.T) {
	// Natural exit: Kill after Wait is a no-op, Wait is repeatable.
	p, err := Start(context.Background(), helperCmd("exit3", "x"), PriorityLow)
	if err != nil {
		t.Fatal(err)
	}
	err1 := waitTimeout(t, p, 10*time.Second)
	var ee *exec.ExitError
	if !asExitError(err1, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("want exit status 3, got %v", err1)
	}
	if err := p.Kill(); err != nil {
		t.Fatalf("Kill after Wait: %v", err)
	}
	if err2 := p.Wait(); err2 != err1 {
		t.Fatalf("second Wait returned %v, want %v", err2, err1)
	}

	// Explicit Kill, then concurrent Waits, then Kill again.
	p, err = Start(context.Background(), helperCmd("sleep", "x"), PriorityLow)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	go func() { done <- p.Wait() }()
	go func() { done <- p.Wait() }()
	for range 2 {
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("killed process reported success")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Wait hung after Kill")
		}
	}
	if err := p.Kill(); err != nil {
		t.Fatalf("Kill after exit: %v", err)
	}
}

func asExitError(err error, target **exec.ExitError) bool {
	ee, ok := err.(*exec.ExitError)
	if ok {
		*target = ee
	}
	return ok
}

func TestKillOrphanChecksMarker(t *testing.T) {
	marker := fmt.Sprintf("orphan-%d-%d", os.Getpid(), time.Now().UnixNano())
	// A plain child shares this test's process group: KillOrphan must kill
	// only the PID, never the group (which would include the test itself).
	cmd := helperCmd("sleep", marker)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })

	killed, err := KillOrphan(cmd.Process.Pid, "some-other-job-dir")
	if err != nil || killed {
		t.Fatalf("marker mismatch: killed=%v err=%v", killed, err)
	}
	time.Sleep(50 * time.Millisecond)
	select {
	case <-exited:
		t.Fatal("process was killed despite marker mismatch")
	default:
	}

	killed, err = KillOrphan(cmd.Process.Pid, marker)
	if err != nil || !killed {
		t.Fatalf("marker match: killed=%v err=%v", killed, err)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("orphan still running after KillOrphan")
	}
}

func TestKillOrphanKillsTree(t *testing.T) {
	marker := fmt.Sprintf("orphan-tree-%d-%d", os.Getpid(), time.Now().UnixNano())
	p, gc := startSpawner(t, context.Background(), marker)
	killed, err := KillOrphan(p.PID(), marker)
	if err != nil || !killed {
		t.Fatalf("killed=%v err=%v", killed, err)
	}
	if err := waitTimeout(t, p, 5*time.Second); err == nil {
		t.Fatal("expected a kill error")
	}
	waitGone(t, gc, "grandchild")
}

func TestKillOrphanEdgeCases(t *testing.T) {
	if _, err := KillOrphan(0, "x"); err == nil {
		t.Error("pid 0: expected error")
	}
	if _, err := KillOrphan(-5, "x"); err == nil {
		t.Error("negative pid: expected error")
	}
	if _, err := KillOrphan(os.Getpid(), ""); err == nil {
		t.Error("empty marker: expected error")
	}
	if killed, err := KillOrphan(os.Getpid(), "transcode"); killed || err != nil {
		t.Errorf("self: killed=%v err=%v", killed, err)
	}
	// A process that has exited and been reaped.
	cmd := helperCmd("exit3", "x")
	_ = cmd.Run()
	if killed, err := KillOrphan(cmd.Process.Pid, "marker=x"); killed || err != nil {
		t.Errorf("dead pid: killed=%v err=%v", killed, err)
	}
}
