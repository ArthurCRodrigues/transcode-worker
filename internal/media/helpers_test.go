package media

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

var (
	fakeOnce sync.Once
	fakeDir  string
	fakeBin  string
	fakeErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if fakeDir != "" {
		_ = os.RemoveAll(fakeDir)
	}
	os.Exit(code)
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// fakeTool returns the path of a copy of testdata/fakeffmpeg named name
// ("ffmpeg-ok", "ffprobe-hang", ...) in a fresh per-test directory. The
// binary is built once per test run.
func fakeTool(t *testing.T, name string) string {
	t.Helper()
	fakeOnce.Do(func() {
		goBin, err := exec.LookPath("go")
		if err != nil {
			fakeErr = err
			return
		}
		if fakeDir, fakeErr = os.MkdirTemp("", "fakeffmpeg-"); fakeErr != nil {
			return
		}
		fakeBin = filepath.Join(fakeDir, "fakeffmpeg"+exeSuffix())
		out, err := exec.Command(goBin, "build", "-o", fakeBin, "./testdata/fakeffmpeg").CombinedOutput()
		if err != nil {
			fakeErr = &buildError{err, string(out)}
		}
	})
	if fakeErr != nil {
		t.Skipf("cannot build fake ffmpeg: %v", fakeErr)
	}
	dst := filepath.Join(t.TempDir(), name+exeSuffix())
	// Hard links are cheap, but not on Windows: no link to an executable can
	// be deleted while any process runs it, so parallel tests sharing one
	// binary would fail each other's TempDir cleanup.
	if runtime.GOOS == "windows" || os.Link(fakeBin, dst) != nil {
		copyTestFile(t, fakeBin, dst, 0o755)
	}
	return dst
}

type buildError struct {
	err error
	out string
}

func (e *buildError) Error() string { return e.err.Error() + "\n" + e.out }

func copyTestFile(t *testing.T, src, dst string, perm os.FileMode) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

// fakeArgs returns the argument lists the fake binary at path was run with.
func fakeArgs(t *testing.T, path string) [][]string {
	t.Helper()
	f, err := os.Open(path + ".args")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var all [][]string
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var a []string
		if err := json.Unmarshal(sc.Bytes(), &a); err != nil {
			t.Fatal(err)
		}
		all = append(all, a)
	}
	return all
}

// testLogger logs through t.Log so failures show the pipeline's view.
func testLogger(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(tWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

type tWriter struct{ t *testing.T }

func (w tWriter) Write(p []byte) (int, error) {
	w.t.Helper()
	w.t.Log(string(p))
	return len(p), nil
}

// fastRetry keeps publish retries short in tests.
var fastRetry = retryPolicy{Attempts: 3, Min: time.Millisecond, Max: 5 * time.Millisecond}

// basicJob is a valid two-rendition job used across tests.
func basicJob(id string) *protocol.Job {
	return &protocol.Job{
		JobID: id,
		Input: protocol.Input{SourceURL: "/raw/movie.mkv"},
		Outputs: []protocol.Output{
			{Resolution: "720p", Bitrate: "2500k", Codec: "h264", DestPath: "/processed/movie/720p"},
			{Resolution: "480p", Bitrate: "1M", Codec: "libx264", DestPath: "processed/movie/480p"},
		},
	}
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected %s to exist: %v", path, err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Fatalf("expected %s not to exist", path)
	}
}
