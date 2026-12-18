package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// The test binary doubles as a fake "real ffmpeg" when CHAOSFFMPEG_FAKE=1:
// it records its PID, prints ffmpeg-like progress every 50ms for FAKE_MS
// milliseconds, then exits with FAKE_EXIT.
func TestMain(m *testing.M) {
	if os.Getenv("CHAOSFFMPEG_FAKE") == "1" {
		fakeFFmpeg()
		return
	}
	os.Exit(m.Run())
}

func fakeFFmpeg() {
	if f := os.Getenv("FAKE_PIDFILE"); f != "" {
		_ = os.WriteFile(f, []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	ms, _ := strconv.Atoi(os.Getenv("FAKE_MS"))
	code, _ := strconv.Atoi(os.Getenv("FAKE_EXIT"))
	deadline := time.Now().Add(time.Duration(ms) * time.Millisecond)
	for i := 0; time.Now().Before(deadline); i++ {
		fmt.Printf("out_time_us=%d\nprogress=continue\n", i*50000)
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Println("progress=end")
	os.Exit(code)
}

var shimPath string

func buildShim(t *testing.T) string {
	t.Helper()
	if shimPath != "" {
		return shimPath
	}
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not on PATH")
	}
	out := filepath.Join(os.TempDir(), fmt.Sprintf("chaosffmpeg-test-%d", os.Getpid()))
	if runtime.GOOS == "windows" {
		out += ".exe"
	}
	if b, err := exec.Command(gobin, "build", "-o", out, ".").CombinedOutput(); err != nil {
		t.Fatalf("build shim: %v\n%s", err, b)
	}
	shimPath = out
	return out
}

// lockedBuffer is a bytes.Buffer safe to read while exec writes to it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type shimRun struct {
	cmd     *exec.Cmd
	stdout  *lockedBuffer
	stderr  *lockedBuffer
	pidfile string
	state   string
}

func startShim(t *testing.T, profile string, fakeMS int, args ...string) *shimRun {
	t.Helper()
	shim := buildShim(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	r := &shimRun{stdout: &lockedBuffer{}, stderr: &lockedBuffer{}, pidfile: filepath.Join(dir, "pid"), state: filepath.Join(dir, "state")}
	r.cmd = exec.Command(shim, args...)
	r.cmd.Env = append(os.Environ(),
		"CHAOSFFMPEG_FAKE=1", "CHAOS_REAL_FFMPEG="+self, "CHAOS_FFMPEG_SEED=99",
		"CHAOS_FFMPEG_PROFILE="+profile, "CHAOS_FFMPEG_STATE="+r.state,
		"FAKE_PIDFILE="+r.pidfile, "FAKE_MS="+strconv.Itoa(fakeMS), "FAKE_EXIT=3")
	r.cmd.Stdout, r.cmd.Stderr = r.stdout, r.stderr
	// Bound Wait even if an orphaned grandchild still holds the pipes open.
	r.cmd.WaitDelay = 5 * time.Second
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.cmd.Process.Kill(); r.killFake(); _ = r.cmd.Wait() })
	return r
}

func (r *shimRun) wait(t *testing.T, timeout time.Duration) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- r.cmd.Wait() }()
	select {
	case err := <-done:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0
	case <-time.After(timeout):
		t.Fatalf("shim did not exit within %v; stderr:\n%s", timeout, r.stderr)
		return -1
	}
}

func (r *shimRun) fakePID() int {
	b, err := os.ReadFile(r.pidfile)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(string(b))
	return n
}

func (r *shimRun) killFake() {
	if pid := r.fakePID(); pid > 0 {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	}
}

func alive(pid int) bool {
	ok, _ := process.PidExists(int32(pid))
	if !ok {
		return false
	}
	// A zombie (exited, not yet reaped) counts as dead.
	if p, err := process.NewProcess(int32(pid)); err == nil {
		if st, err := p.Status(); err == nil && len(st) > 0 && st[0] == process.Zombie {
			return false
		}
	}
	return true
}

var hlsArgs = []string{"-hide_banner", "-i", "in.mkv", "-f", "hls", "out/index.m3u8"}

func TestDecide(t *testing.T) {
	p := Profile{Crash: 0.2, Hang: 0.1, Exit: 0.1, MinDelayMS: 10, MaxDelayMS: 20}
	counts := map[Fault]int{}
	for n := 0; n < 5000; n++ {
		f, d := Decide(p, 1, 0xabc, n)
		f2, d2 := Decide(p, 1, 0xabc, n)
		if f != f2 || d != d2 {
			t.Fatal("Decide is not deterministic")
		}
		if (f == Crash || f == Hang) && (d < 10*time.Millisecond || d > 20*time.Millisecond) {
			t.Fatalf("delay %v outside window", d)
		}
		counts[f]++
	}
	near := func(got int, want float64) bool { return float64(got) > want*5000*0.8 && float64(got) < want*5000*1.2 }
	if !near(counts[Crash], 0.2) || !near(counts[Hang], 0.1) || !near(counts[Exit], 0.1) || !near(counts[Pass], 0.6) {
		t.Fatalf("rates off: %v", counts)
	}
	if f, _ := Decide(Profile{}, 1, 2, 3); f != Pass {
		t.Fatal("zero profile must pass")
	}
}

func TestIsEncode(t *testing.T) {
	cases := map[string]bool{
		"-hide_banner -encoders": false,
		"-version":               false,
		"-f lavfi -i testsrc -c:v h264_nvenc -f null -":      false,
		"-i a.mkv -f hls -hls_time 4 out/index.m3u8":         true,
		"-i a.mkv -map 0 out/360p/index.m3u8":                true,
		"-i a.mkv -hls_segment_filename seg_%03d.ts -f null": false,
	}
	for args, want := range cases {
		if got := isEncode(strings.Fields(args)); got != want {
			t.Errorf("isEncode(%q) = %v, want %v", args, got, want)
		}
	}
}

func TestArgsKeyStripsTempDirs(t *testing.T) {
	a := argsKey([]string{"-i", "/tmp/run-123/nas/a.mkv", "/tmp/run-123/w1/out.m3u8"}, []string{"/tmp/run-123"})
	b := argsKey([]string{"-i", "/tmp/run-999/nas/a.mkv", "/tmp/run-999/w1/out.m3u8"}, []string{"/tmp/run-999"})
	if a != b {
		t.Fatal("stripped keys differ")
	}
	if a == argsKey([]string{"-i", "/x/nas/b.mkv"}, nil) {
		t.Fatal("different args, same key")
	}
}

func TestPassThrough(t *testing.T) {
	r := startShim(t, "", 200, hlsArgs...)
	if code := r.wait(t, 10*time.Second); code != 3 {
		t.Fatalf("exit code %d, want the real ffmpeg's 3; stderr %s", code, r.stderr)
	}
	if !strings.Contains(r.stdout.String(), "progress=end") {
		t.Fatalf("stdout not forwarded: %q", r.stdout)
	}
}

func TestExitFault(t *testing.T) {
	r := startShim(t, `{"exit":1}`, 200, hlsArgs...)
	if code := r.wait(t, 10*time.Second); code != 1 {
		t.Fatalf("exit code %d", code)
	}
	if !strings.Contains(r.stderr.String(), "injected failure") {
		t.Fatalf("stderr: %s", r.stderr)
	}
	if r.fakePID() != 0 {
		t.Fatal("real ffmpeg should not have run")
	}
	ev, _ := os.ReadFile(filepath.Join(r.state, "events.log"))
	if !strings.Contains(string(ev), `"fault":"exit"`) {
		t.Fatalf("events.log: %s", ev)
	}
}

func TestProbesAreNeverFaulted(t *testing.T) {
	r := startShim(t, `{"exit":1}`, 50, "-hide_banner", "-encoders")
	if code := r.wait(t, 10*time.Second); code != 3 {
		t.Fatalf("probe was faulted: exit %d, stderr %s", code, r.stderr)
	}
}

func TestProfileFileOverridesEnv(t *testing.T) {
	r := startShim(t, `{"exit":1}`, 50, hlsArgs...)
	r.wait(t, 10*time.Second)
	// Turn faults off at runtime via profile.json, as the harness does.
	if err := os.WriteFile(filepath.Join(r.state, "profile.json"), []byte(`{"exit":0}`), 0o644); err != nil {
		t.Fatal(err)
	}
	r2 := exec.Command(r.cmd.Path, hlsArgs...)
	r2.Env = r.cmd.Env
	err := r2.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("profile.json did not disable faults: %v", err)
	}
}

func TestCrashKillsTheEncoder(t *testing.T) {
	r := startShim(t, `{"crash":1,"min_delay_ms":300,"max_delay_ms":400}`, 30000, hlsArgs...)
	start := time.Now()
	if code := r.wait(t, 10*time.Second); code != 1 {
		t.Fatalf("exit code %d", code)
	}
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("crashed too early (%v): not mid-encode", d)
	}
	if !strings.Contains(r.stdout.String(), "progress=continue") {
		t.Fatal("progress should flow before the crash")
	}
	pid := r.fakePID()
	if pid == 0 {
		t.Fatal("real ffmpeg never started")
	}
	deadline := time.Now().Add(3 * time.Second)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if alive(pid) {
		t.Fatal("encoder survived the injected crash")
	}
}

func TestHangIgnoresSIGTERMAndDiesWithKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	r := startShim(t, `{"hang":1,"min_delay_ms":200,"max_delay_ms":250}`, 30000, hlsArgs...)
	time.Sleep(800 * time.Millisecond)
	before := strings.Count(r.stdout.String(), "progress=continue")
	if before == 0 {
		t.Fatal("no progress before the hang")
	}
	_ = r.cmd.Process.Signal(syscall.SIGTERM)
	time.Sleep(600 * time.Millisecond)
	if after := strings.Count(r.stdout.String(), "progress=continue"); after != before {
		t.Fatalf("progress kept flowing during the hang (%d -> %d)", before, after)
	}
	if r.cmd.ProcessState != nil {
		t.Fatal("hung shim exited on SIGTERM")
	}
	if err := r.cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("hung shim died on SIGTERM: %v", err)
	}
	pid := r.fakePID()
	_ = r.cmd.Process.Kill()
	if runtime.GOOS != "linux" {
		// Only Linux has parent-death signals. Elsewhere the frozen encoder
		// outlives the shim and keeps its stdout pipe open, so Wait would
		// block forever; kill it too (in production the worker kills the
		// whole process group).
		r.killFake()
		_ = r.cmd.Wait()
		return
	}
	_ = r.cmd.Wait()
	deadline := time.Now().Add(3 * time.Second)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if alive(pid) {
		t.Fatal("frozen encoder survived its shim being killed")
	}
}

func TestDeterministicAcrossRuns(t *testing.T) {
	seq := func() string {
		r := startShim(t, `{"exit":0.5}`, 0, hlsArgs...)
		r.wait(t, 10*time.Second)
		var out []string
		for i := 0; i < 12; i++ {
			c := exec.Command(r.cmd.Path, hlsArgs...)
			c.Env = r.cmd.Env
			err := c.Run()
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				out = append(out, strconv.Itoa(ee.ExitCode()))
			} else {
				out = append(out, "0")
			}
		}
		return strings.Join(out, ",")
	}
	a, b := seq(), seq()
	if a != b {
		t.Fatalf("fresh state dirs with the same seed gave different sequences:\n%s\n%s", a, b)
	}
	if !strings.Contains(a, "1") || !strings.Contains(a, "3") {
		t.Fatalf("expected a mix of faults and passes: %s", a)
	}
}
