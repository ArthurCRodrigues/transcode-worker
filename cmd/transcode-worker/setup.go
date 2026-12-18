package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/config"
	"github.com/ArthurCRodrigues/transcode-worker/internal/discovery"
	"github.com/ArthurCRodrigues/transcode-worker/internal/media"
	"github.com/ArthurCRodrigues/transcode-worker/internal/store"
	"github.com/ArthurCRodrigues/transcode-worker/internal/sysstats"
	"github.com/ArthurCRodrigues/transcode-worker/internal/version"
)

// ===== init =====

func cmdInit(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("init", stderr)
	path := fs.String("config", "", "where to write the config (default: "+config.DefaultPath()+")")
	orch := fs.String("orchestrator", "", `orchestrator URL, e.g. http://192.168.1.10:8080, or "auto" (mDNS)`)
	nas := fs.String("nas", "", `where the NAS share is mounted here, e.g. /mnt/nas or \\NAS\media`)
	id := fs.String("worker-id", "", "worker name (default: hostname)")
	token := fs.String("token", "", "shared auth token, if the orchestrator requires one")
	force := fs.Bool("force", false, "overwrite an existing config file")
	if code, ok := parseFlags(fs, args); !ok {
		return code
	}
	if *orch == "" || *nas == "" {
		fmt.Fprintln(stderr, "init needs --orchestrator and --nas, e.g.\n  transcode-worker init --orchestrator http://192.168.1.10:8080 --nas /mnt/nas")
		return exitUsage
	}
	cfg := config.Default()
	cfg.OrchestratorURL, cfg.NASMountPath, cfg.WorkerID, cfg.AuthToken = *orch, *nas, *id, *token
	if err := cfg.Normalize(); err != nil {
		fmt.Fprintf(stderr, "invalid settings: %v\n", err)
		return exitUsage
	}
	if *id == "" {
		cfg.WorkerID = "" // keep "use the hostname" semantics in the file
	}
	target := *path
	if target == "" {
		target = config.DefaultPath()
	}
	if _, err := os.Stat(target); err == nil && !*force {
		fmt.Fprintf(stderr, "%s already exists (use --force to overwrite)\n", target)
		return exitFailure
	}
	if err := cfg.Write(target); err != nil {
		fmt.Fprintf(stderr, "could not write %s: %v\n", target, err)
		if errors.Is(err, os.ErrPermission) {
			fmt.Fprintln(stderr, "hint: run with sudo/Administrator, or pass --config with a path you can write")
		}
		return exitFailure
	}
	fmt.Fprintf(stdout, "wrote %s\nnext steps:\n  transcode-worker check --config %s\n  transcode-worker service install --config %s\n", target, target, target)
	return exitOK
}

// ===== probe =====

func cmdProbe(args []string, stdout, stderr io.Writer) int {
	var cf commonFlags
	fs := newFlagSet("probe", stderr)
	cf.register(fs)
	asJSON := fs.Bool("json", false, "print JSON")
	if code, ok := parseFlags(fs, args); !ok {
		return code
	}
	cfg := loadOrDefault(&cf)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	log := newLogger(cfg.LogLevel, "text", stderr)
	caps, err := media.DetectCapabilities(ctx, probeOptions(cfg, log))
	if err != nil {
		fmt.Fprintf(stderr, "ffmpeg not usable: %v\n", err)
		return exitFailure
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(caps)
		return exitOK
	}
	fmt.Fprintf(stdout, "ffmpeg     %s\nencoders   %s\nhw accel   %s\ntags       %s\n",
		caps.FFmpegVersion, joinOr(caps.Encoders, "none"), joinOr(caps.HWAccels, "none (software only)"), joinOr(caps.Tags, "none"))
	return exitOK
}

// loadOrDefault loads the config, falling back to defaults (plus flags) when
// it is incomplete; probe and check must work before `init` has been run.
func loadOrDefault(cf *commonFlags) *config.Config {
	if cfg, err := cf.load(); err == nil {
		return cfg
	}
	cfg := config.Default()
	return &cfg
}

// ===== check (doctor) =====

type checker struct {
	out          io.Writer
	fails, warns int
}

func (c *checker) report(tag, name, detail string) {
	fmt.Fprintf(c.out, "  %-6s %-13s %s\n", tag, name, detail)
}
func (c *checker) ok(name, format string, a ...any) {
	c.report("[ok]", name, fmt.Sprintf(format, a...))
}
func (c *checker) warn(name, format string, a ...any) {
	c.warns++
	c.report("[warn]", name, fmt.Sprintf(format, a...))
}
func (c *checker) fail(name, format string, a ...any) {
	c.fails++
	c.report("[FAIL]", name, fmt.Sprintf(format, a...))
}

func cmdCheck(args []string, stdout, stderr io.Writer) int {
	var cf commonFlags
	fs := newFlagSet("check", stderr)
	cf.register(fs)
	if code, ok := parseFlags(fs, args); !ok {
		return code
	}
	c := &checker{out: stdout}
	fmt.Fprintf(stdout, "%s\n\n", version.String())
	ctx := context.Background()

	cfg, err := cf.load()
	if err != nil {
		c.fail("config", "%v", err)
		fmt.Fprintf(stdout, "\nfix the configuration first (transcode-worker init --help). Searched: %s\n", strings.Join(config.SearchPaths(), ", "))
		return exitFailure
	}
	c.ok("config", "%s (worker_id %q)", cfgSource(cfg), cfg.WorkerID)

	// ffmpeg / encoders
	if p, err := exec.LookPath(cfg.FFmpegPath); err != nil {
		c.fail("ffmpeg", "%q not found: install ffmpeg (%s) or set ffmpeg_path", cfg.FFmpegPath, ffmpegHint())
	} else {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		caps, err := media.DetectCapabilities(pctx, probeOptions(cfg, slog.New(slog.DiscardHandler)))
		cancel()
		switch {
		case err != nil:
			c.fail("ffmpeg", "%s does not run: %v", p, err)
		case len(caps.HWAccels) == 0:
			c.ok("ffmpeg", "%s (%s)", caps.FFmpegVersion, p)
			c.warn("encoders", "software only: %s (works, just slower; GPU encoders were not usable)", joinOr(caps.Encoders, "none"))
		default:
			c.ok("ffmpeg", "%s (%s)", caps.FFmpegVersion, p)
			c.ok("encoders", "%s (hardware: %s)", strings.Join(caps.Encoders, ", "), strings.Join(caps.HWAccels, ", "))
		}
	}
	if _, err := exec.LookPath(cfg.FFprobePath); err != nil {
		c.fail("ffprobe", "%q not found (it ships with ffmpeg)", cfg.FFprobePath)
	}

	// NAS share
	if err := sysstats.CheckDir(ctx, cfg.NASMountPath, true, 10*time.Second); err != nil {
		c.fail("nas", "%s: %v", cfg.NASMountPath, err)
	} else {
		c.ok("nas", "%s is readable and writable", cfg.NASMountPath)
	}
	if runtime.GOOS == "windows" && driveLetter.MatchString(cfg.NASMountPath) {
		c.warn("nas", "drive letters are invisible to Windows services; prefer a UNC path like \\\\NAS\\media")
	}

	// Scratch space
	if err := os.MkdirAll(cfg.TempDir, 0o755); err != nil {
		c.fail("temp_dir", "%s: %v", cfg.TempDir, err)
	} else if err := sysstats.CheckDir(ctx, cfg.TempDir, true, 5*time.Second); err != nil {
		c.fail("temp_dir", "%s: %v", cfg.TempDir, err)
	} else if free, err := sysstats.DiskFreeBytes(cfg.TempDir); err == nil {
		if free < (cfg.MinFreeDiskMB<<20)*2 {
			c.warn("temp_dir", "%s has only %s free; long 4K movies need tens of GB", cfg.TempDir, humanBytes(free))
		} else {
			c.ok("temp_dir", "%s (%s free)", cfg.TempDir, humanBytes(free))
		}
	}

	// State dir / running instance
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		c.fail("state_dir", "%s: %v", cfg.StateDir, err)
	} else if st, err := store.Open(cfg.StateDir); errors.Is(err, store.ErrLocked) {
		c.ok("state_dir", "%s (in use by a running worker: good)", cfg.StateDir)
	} else if err != nil {
		c.fail("state_dir", "%s: %v", cfg.StateDir, err)
	} else {
		pending, _ := st.PendingResults()
		_ = st.Close()
		if len(pending) > 0 {
			c.warn("state_dir", "%s holds %d undelivered result(s); they are sent when the worker runs", cfg.StateDir, len(pending))
		} else {
			c.ok("state_dir", "%s", cfg.StateDir)
		}
	}

	// Orchestrator
	base := cfg.OrchestratorURL
	if base == "auto" {
		u, err := discovery.Lookup(ctx, 5*time.Second)
		if err != nil {
			c.fail("orchestrator", "auto-discovery found nothing (%v); is the NAS advertising _transcode-orch._tcp?", err)
			base = ""
		} else {
			c.ok("discovery", "found %s", u)
			base = u
		}
	}
	if base != "" {
		if code, err := reachable(ctx, base); err != nil {
			c.fail("orchestrator", "%s unreachable: %v", base, err)
		} else {
			c.ok("orchestrator", "%s answered (HTTP %d)", base, code)
		}
	}

	fmt.Fprintln(stdout)
	switch {
	case c.fails > 0:
		fmt.Fprintf(stdout, "%d problem(s) found.\n", c.fails)
		return exitFailure
	case c.warns > 0:
		fmt.Fprintf(stdout, "ready, with %d warning(s).\n", c.warns)
	default:
		fmt.Fprintln(stdout, "all good: this machine is ready to transcode.")
	}
	return exitOK
}

// reachable reports whether anything HTTP answers at base. It deliberately
// does not register, so running `check` leaves no trace on the orchestrator.
func reachable(ctx context.Context, base string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", version.UserAgent())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func ffmpegHint() string {
	switch runtime.GOOS {
	case "windows":
		return "winget install Gyan.FFmpeg"
	case "darwin":
		return "brew install ffmpeg"
	default:
		return "e.g. sudo apt install ffmpeg / sudo dnf install ffmpeg"
	}
}

func joinOr(s []string, empty string) string {
	if len(s) == 0 {
		return empty
	}
	return strings.Join(s, ", ")
}

func humanBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
