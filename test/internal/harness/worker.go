package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// WorkerSpec describes a worker process.
type WorkerSpec struct {
	ID              string
	Binary          string
	OrchestratorURL string
	NASDir          string
	// Dir is the worker's private root: state/, temp/, home/, config.yml, worker.log.
	Dir string
	// Env overrides or adds environment variables (e.g. WORKER_FFMPEG_PATH).
	Env map[string]string
	// Unset removes variables (applied last), e.g. to test a config file alone.
	Unset []string
	// Args default to ["run"].
	Args []string
}

// Exit records one end of a worker process.
type Exit struct {
	At       time.Time
	PID      int
	Code     int // -1 when killed by a signal
	Expected bool
	Uptime   time.Duration
	Err      string
}

// Worker is a supervised transcode-worker process. Methods are safe for
// concurrent use.
type Worker struct {
	Spec     WorkerSpec
	StateDir string
	TempDir  string
	HomeDir  string
	LogPath  string
	Config   string

	mu       sync.Mutex
	cmd      *exec.Cmd
	done     chan struct{}
	started  time.Time
	expected bool
	starts   int
	exits    []Exit
	maxRSS   uint64
	logFile  *os.File
}

// NewWorker prepares the directories of a worker (does not start it).
func NewWorker(spec WorkerSpec) (*Worker, error) {
	if spec.ID == "" || spec.Binary == "" || spec.Dir == "" {
		return nil, errors.New("worker spec needs ID, Binary and Dir")
	}
	w := &Worker{
		Spec:     spec,
		StateDir: filepath.Join(spec.Dir, "state"),
		TempDir:  filepath.Join(spec.Dir, "temp"),
		HomeDir:  filepath.Join(spec.Dir, "home"),
		LogPath:  filepath.Join(spec.Dir, "worker.log"),
		Config:   filepath.Join(spec.Dir, "config.yml"),
	}
	for _, d := range []string{w.StateDir, w.TempDir, w.HomeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	// A config file of our own, so a system-wide config on the developer's
	// machine (/etc/transcode-worker/...) can never leak into a test. Every
	// setting comes from WORKER_* env vars, which override the file.
	cfg := "# written by the test harness; all settings come from WORKER_* env vars\nlog_format: json\n"
	if err := os.WriteFile(w.Config, []byte(cfg), 0o600); err != nil {
		return nil, err
	}
	return w, nil
}

// DefaultEnv is the worker configuration used by the harness: fast,
// deterministic software encodes and a 1s heartbeat.
func (w *Worker) DefaultEnv() map[string]string {
	return map[string]string{
		"WORKER_CONFIG":           w.Config,
		"WORKER_ORCHESTRATOR_URL": w.Spec.OrchestratorURL,
		"WORKER_WORKER_ID":        w.Spec.ID,
		"WORKER_NAS_MOUNT_PATH":   w.Spec.NASDir,
		"WORKER_TEMP_DIR":         w.TempDir,
		"WORKER_STATE_DIR":        w.StateDir,
		"WORKER_SYNC_INTERVAL":    "1s",
		"WORKER_LOG_FORMAT":       "json",
		"WORKER_LOG_LEVEL":        "debug",
		"WORKER_PRIORITY":         "normal",
		"WORKER_HWACCEL":          "none",
		"WORKER_X264_PRESET":      "ultrafast",
		// The test machine is busy running other workers: never report
		// "someone is using this PC".
		"WORKER_BUSY_CPU_PERCENT": "0",
		"WORKER_BUSY_RAM_PERCENT": "0",
		"WORKER_MIN_FREE_DISK_MB": "64",
	}
}

// Environ builds the process environment: the parent's minus any WORKER_*
// and CHAOS_* variables, with HOME/XDG/TMP pointed into the worker's dir,
// plus DefaultEnv and Spec.Env.
func (w *Worker) Environ() []string {
	vars := map[string]string{}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(strings.ToUpper(k), "WORKER_") || strings.HasPrefix(strings.ToUpper(k), "CHAOS_") {
			continue
		}
		vars[k] = v
	}
	home := w.HomeDir
	vars["HOME"] = home
	vars["XDG_CONFIG_HOME"] = filepath.Join(home, ".config")
	vars["XDG_STATE_HOME"] = filepath.Join(home, ".local", "state")
	vars["XDG_CACHE_HOME"] = filepath.Join(home, ".cache")
	vars["TMPDIR"] = w.TempDir
	if runtime.GOOS == "windows" {
		vars["USERPROFILE"] = home
		vars["APPDATA"] = filepath.Join(home, "AppData", "Roaming")
		vars["LOCALAPPDATA"] = filepath.Join(home, "AppData", "Local")
		vars["TMP"], vars["TEMP"] = w.TempDir, w.TempDir
	}
	for k, v := range w.DefaultEnv() {
		vars[k] = v
	}
	for k, v := range w.Spec.Env {
		vars[k] = v
	}
	for _, k := range w.Spec.Unset {
		delete(vars, k)
	}
	out := make([]string, 0, len(vars))
	for k, v := range vars {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// Start launches the process (again, after an exit). Output is appended to LogPath.
func (w *Worker) Start() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cmd != nil {
		return fmt.Errorf("worker %s already running", w.Spec.ID)
	}
	f, err := os.OpenFile(w.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	w.starts++
	hdr, _ := json.Marshal(map[string]any{"harness": "start", "worker": w.Spec.ID, "n": w.starts, "time": time.Now().Format(time.RFC3339Nano)})
	_, _ = f.Write(append(hdr, '\n'))
	args := w.Spec.Args
	if len(args) == 0 {
		args = []string{"run"}
	}
	cmd := exec.Command(w.Spec.Binary, args...)
	cmd.Env = w.Environ()
	cmd.Dir = w.Spec.Dir
	cmd.Stdout, cmd.Stderr = f, f
	setProcAttrs(cmd)
	if err := cmd.Start(); err != nil {
		f.Close()
		return fmt.Errorf("start worker %s: %w", w.Spec.ID, err)
	}
	w.cmd, w.logFile, w.expected, w.started = cmd, f, false, time.Now()
	done := make(chan struct{})
	w.done = done
	go w.reap(cmd, f, done)
	return nil
}

func (w *Worker) reap(cmd *exec.Cmd, f *os.File, done chan struct{}) {
	err := cmd.Wait()
	w.mu.Lock()
	e := Exit{At: time.Now(), PID: cmd.Process.Pid, Code: cmd.ProcessState.ExitCode(), Expected: w.expected, Uptime: time.Since(w.started)}
	if err != nil {
		e.Err = err.Error()
	}
	w.exits = append(w.exits, e)
	hdr, _ := json.Marshal(map[string]any{"harness": "exit", "worker": w.Spec.ID, "code": e.Code, "expected": e.Expected, "error": e.Err, "time": e.At.Format(time.RFC3339Nano)})
	_, _ = f.Write(append(hdr, '\n'))
	f.Close()
	w.cmd = nil
	w.mu.Unlock()
	close(done)
}

// Running reports whether the process is alive.
func (w *Worker) Running() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cmd != nil
}

// PID of the running process (0 if not running).
func (w *Worker) PID() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cmd == nil {
		return 0
	}
	return w.cmd.Process.Pid
}

// Starts counts how many times the process was started.
func (w *Worker) Starts() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.starts
}

func (w *Worker) signal(kill bool) (chan struct{}, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cmd == nil {
		return nil, fmt.Errorf("worker %s is not running", w.Spec.ID)
	}
	w.expected = true
	var err error
	if kill {
		err = w.cmd.Process.Kill()
	} else {
		err = terminate(w.cmd.Process)
	}
	return w.done, err
}

// Kill ends the process abruptly (SIGKILL / TerminateProcess): a power cut.
func (w *Worker) Kill() error {
	_, err := w.signal(true)
	return err
}

// Terminate asks for a graceful shutdown (SIGTERM). Unsupported on Windows.
func (w *Worker) Terminate() error {
	_, err := w.signal(false)
	return err
}

// Wait waits for the current process to exit and returns its exit record.
func (w *Worker) Wait(ctx context.Context) (Exit, error) {
	w.mu.Lock()
	done := w.done
	w.mu.Unlock()
	if done == nil {
		return Exit{}, errors.New("never started")
	}
	select {
	case <-done:
	case <-ctx.Done():
		return Exit{}, ctx.Err()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.exits[len(w.exits)-1], nil
}

// Stop terminates gracefully, then kills after grace. Safe if not running.
func (w *Worker) Stop(grace time.Duration) {
	if !w.Running() {
		return
	}
	if runtime.GOOS != "windows" && w.Terminate() == nil {
		ctx, cancel := context.WithTimeout(context.Background(), grace)
		_, err := w.Wait(ctx)
		cancel()
		if err == nil {
			return
		}
	}
	_ = w.Kill()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = w.Wait(ctx)
}

// Exits returns every recorded exit.
func (w *Worker) Exits() []Exit {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]Exit(nil), w.exits...)
}

// UnexpectedExits are exits the harness did not cause (crashes, panics).
func (w *Worker) UnexpectedExits() []Exit {
	var out []Exit
	for _, e := range w.Exits() {
		if !e.Expected {
			out = append(out, e)
		}
	}
	return out
}

// SampleRSS records the process's resident memory and returns it.
func (w *Worker) SampleRSS() (uint64, error) {
	pid := w.PID()
	if pid == 0 {
		return 0, errors.New("not running")
	}
	p, err := process.NewProcess(int32(pid))
	if err != nil {
		return 0, err
	}
	mi, err := p.MemoryInfo()
	if err != nil {
		return 0, err
	}
	w.mu.Lock()
	w.maxRSS = max(w.maxRSS, mi.RSS)
	w.mu.Unlock()
	return mi.RSS, nil
}

// MaxRSS is the highest sampled RSS in bytes.
func (w *Worker) MaxRSS() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.maxRSS
}

// LogTail returns the last n lines of the worker's log.
func (w *Worker) LogTail(n int) string {
	data, err := os.ReadFile(w.LogPath)
	if err != nil {
		return "(no log: " + err.Error() + ")"
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n"))
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return string(bytes.Join(lines, []byte("\n")))
}

// LogContains reports whether the log contains s.
func (w *Worker) LogContains(s string) bool {
	data, err := os.ReadFile(w.LogPath)
	return err == nil && bytes.Contains(data, []byte(s))
}

// ScanLog returns log lines that match any of the needles (e.g. "panic:",
// "DATA RACE"), with a little context.
func (w *Worker) ScanLog(needles ...string) []string {
	f, err := os.Open(w.LogPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, _ := io.ReadAll(f)
	var out []string
	for _, l := range strings.Split(string(data), "\n") {
		for _, n := range needles {
			if strings.Contains(l, n) {
				out = append(out, l)
				break
			}
		}
	}
	return out
}
