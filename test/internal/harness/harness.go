// Package harness runs real transcode-worker processes for the black-box
// e2e and chaos tests: it builds binaries, gives every worker an isolated
// environment (own state dir, scratch dir, HOME and config file, all settings
// via WORKER_* env vars), captures logs, samples memory, and inspects what a
// worker leaves behind (orphan processes, scratch dirs, undelivered results).
package harness

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Module is the module path of this repository.
const Module = "github.com/ArthurCRodrigues/transcode-worker"

// WorkerPackage is the worker's main package.
const WorkerPackage = Module + "/cmd/transcode-worker"

// ExeSuffix is ".exe" on Windows.
func ExeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func goTool() string {
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	if root := os.Getenv("GOROOT"); root != "" {
		return filepath.Join(root, "bin", "go"+ExeSuffix())
	}
	return "go"
}

// Build compiles pkg (an import path inside this module) to out.
func Build(pkg, out string, race bool) error {
	args := []string{"build", "-o", out}
	if race {
		args = append(args, "-race")
	}
	args = append(args, pkg)
	cmd := exec.Command(goTool(), args...)
	cmd.Env = os.Environ()
	if !race {
		cmd.Env = append(cmd.Env, "CGO_ENABLED=0")
	}
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go build %s: %w\n%s", pkg, err, b)
	}
	return nil
}

// BuildWorker compiles cmd/transcode-worker into dir and returns its path.
func BuildWorker(dir string, race bool) (string, error) {
	out := filepath.Join(dir, "transcode-worker"+ExeSuffix())
	return out, Build(WorkerPackage, out, race)
}

// RequireFFmpegMain is TestMain's version of testutil.RequireFFmpeg: it
// returns a non-empty reason to skip the whole package, or exits the process
// when TRANSCODE_REQUIRE_FFMPEG=1 and ffmpeg is missing.
func RequireFFmpegMain() string {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			if os.Getenv("TRANSCODE_REQUIRE_FFMPEG") == "1" {
				fmt.Fprintf(os.Stderr, "%s not found on PATH but TRANSCODE_REQUIRE_FFMPEG=1\n", bin)
				os.Exit(1)
			}
			return bin + " not found on PATH"
		}
	}
	return ""
}

// CopyFile copies src to dst (creating parent dirs).
func CopyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o644)
}

// CopyDir copies a directory tree of regular files.
func CopyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		return CopyFile(p, target)
	})
}

// ScratchLeftovers lists entries in a worker's temp dir named after one of
// jobIDs (a job's scratch dir that was never cleaned up).
func ScratchLeftovers(tempDir string, jobIDs []string) ([]string, error) {
	entries, err := os.ReadDir(tempDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, id := range jobIDs {
		ids[id] = true
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if ids[name] || ids[strings.SplitN(name, ".", 2)[0]] {
			out = append(out, filepath.Join(tempDir, name))
		}
	}
	return out, nil
}

// OutboxEntries lists undelivered results (state_dir/outbox/*.json).
func OutboxEntries(stateDir string) ([]string, error) {
	m, err := filepath.Glob(filepath.Join(stateDir, "outbox", "*.json"))
	return m, err
}
