package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/kardianos/service"

	"github.com/ArthurCRodrigues/transcode-worker/internal/config"
)

const serviceName = "transcode-worker"

// systemdUnit replaces kardianos' default unit, which hard-codes
// RestartSec=120 (two minutes of downtime per crash) and does not wait for
// network filesystems. The {{...}} placeholders are kardianos' template syntax.
const systemdUnit = `[Unit]
Description={{Description}}
Documentation=https://github.com/ArthurCRodrigues/transcode-worker
ConditionFileIsExecutable={{Path | cmdEscape}}
Wants=network-online.target
After=network-online.target remote-fs.target
StartLimitIntervalSec=0

[Service]
Type=simple
ExecStart={{Path | cmdEscape}}{{range Arguments}} {{. | cmd}}{{end}}
{{if UserName}}User={{UserName}}
{{end}}Restart=always
RestartSec=5
# The worker stops ffmpeg itself on SIGTERM and reports the job; give it time.
TimeoutStopSec=30
KillMode=mixed
NoNewPrivileges=true
EnvironmentFile=-/etc/default/{{Name}}
EnvironmentFile=-/etc/sysconfig/{{Name}}

[Install]
WantedBy=WANTED_BY
`

// program adapts the worker to kardianos' service lifecycle (Windows SCM).
type program struct {
	run    func(ctx context.Context) error
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *program) Start(service.Service) error {
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.done = make(chan struct{})
	go func() {
		defer close(p.done)
		if err := p.run(ctx); err != nil {
			slog.Error("worker stopped with an error", "error", err)
			os.Exit(exitFailure) // let the service manager's restart policy kick in
		}
	}()
	return nil
}

func (p *program) Stop(service.Service) error {
	p.cancel()
	select {
	case <-p.done:
	case <-time.After(25 * time.Second):
	}
	return nil
}

// isWindowsService reports whether we were started by the Windows Service
// Control Manager. (On Unix, systemd/launchd just send SIGTERM, which the
// normal foreground path already handles.)
func isWindowsService() bool {
	return runtime.GOOS == "windows" && !service.Interactive()
}

// runAsWindowsService runs under the SCM. Services have no console, so logs
// go to a size-capped file in the state directory.
func runAsWindowsService(cfg *config.Config) int {
	logPath := filepath.Join(cfg.StateDir, "logs", serviceName+".log")
	w, err := openRotatingFile(logPath, 10<<20, 3)
	if err != nil {
		return exitFailure
	}
	defer w.Close()
	log := newLogger(cfg.LogLevel, cfg.LogFormat, w)
	slog.SetDefault(log)

	prg := &program{run: func(ctx context.Context) error { return runWorker(ctx, cfg, log) }}
	s, err := service.New(prg, &service.Config{Name: serviceName})
	if err != nil {
		log.Error("cannot start as a service", "error", err)
		return exitFailure
	}
	if err := s.Run(); err != nil {
		log.Error("service run failed", "error", err)
		return exitFailure
	}
	return exitOK
}

func cmdService(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, "usage: transcode-worker service install|uninstall|start|stop|restart|status [--config PATH] [--user]")
		return exitUsage
	}
	action, args := args[0], args[1:]
	fs := newFlagSet("service "+action, stderr)
	configPath := fs.String("config", "", "config file the service will use")
	user := fs.Bool("user", false, "install as a per-user service (Linux/macOS: needed when the NAS is mounted in your login session)")
	username := fs.String("username", "", `Windows: run the service as this account (e.g. ".\alice") so it can reach the SMB share`)
	password := fs.String("password", "", "Windows: password for --username")
	if code, ok := parseFlags(fs, args); !ok {
		return code
	}

	scfg := &service.Config{
		Name:        serviceName,
		DisplayName: "Transcode Worker",
		Description: "Home video transcoding worker (https://github.com/ArthurCRodrigues/transcode-worker)",
		Option:      service.KeyValue{},
	}
	if action == "install" {
		path, err := resolveServiceConfig(*configPath)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return exitUsage
		}
		scfg.Arguments = []string{"run", "--config", path}
		switch runtime.GOOS {
		case "linux":
			wantedBy := "multi-user.target"
			if *user {
				wantedBy = "default.target"
			}
			scfg.Option["SystemdScript"] = strings.Replace(systemdUnit, "WANTED_BY", wantedBy, 1)
		case "darwin":
			scfg.Option["KeepAlive"] = true
			scfg.Option["RunAtLoad"] = true
			scfg.Option["LogOutput"] = true
			// launchd's default PATH lacks Homebrew, where ffmpeg usually lives.
			scfg.EnvVars = map[string]string{"PATH": servicePath("/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin")}
		case "windows":
			scfg.Option["StartType"] = "automatic"
			scfg.Option["DelayedAutoStart"] = true // let the network come up first
			scfg.Option["OnFailure"] = "restart"
			scfg.Option["OnFailureDelayDuration"] = "10s"
			scfg.Option["OnFailureResetPeriod"] = 3600
			if *username != "" {
				scfg.UserName = *username
				scfg.Option["Password"] = *password
				fmt.Fprintln(stderr, `NOTE: the account needs the "Log on as a service" right, or the service fails with error 1069.`+
					"\n      scripts/install.ps1 grants it; otherwise use secpol.msc > Local Policies > User Rights Assignment.")
			}
			// Services only see the boot-time machine PATH; ffmpeg installed with
			// winget lives on the installing user's PATH. Pin the current one.
			scfg.EnvVars = map[string]string{"PATH": servicePath()}
			warnWindowsNAS(path, *username, stderr)
		}
	}
	if *user {
		scfg.Option["UserService"] = true
	}

	s, err := service.New(&program{}, scfg)
	if err != nil {
		fmt.Fprintf(stderr, "service manager not supported here: %v\n", err)
		return exitFailure
	}
	switch action {
	case "status":
		st, err := s.Status()
		switch {
		case errors.Is(err, service.ErrNotInstalled):
			fmt.Fprintln(stdout, "not installed")
		case err != nil:
			fmt.Fprintf(stderr, "status: %v\n", err)
			return exitFailure
		case st == service.StatusRunning:
			fmt.Fprintln(stdout, "running")
		case st == service.StatusStopped:
			fmt.Fprintln(stdout, "stopped")
		default:
			fmt.Fprintln(stdout, "unknown")
		}
		return exitOK
	case "install", "uninstall", "start", "stop", "restart":
		if err := service.Control(s, action); err != nil {
			fmt.Fprintf(stderr, "service %s failed: %v\n", action, err)
			if isPermissionError(err) {
				fmt.Fprintln(stderr, "hint: run it as root/Administrator (sudo transcode-worker service ...), or use --user for a per-user service")
			}
			return exitFailure
		}
		fmt.Fprintf(stdout, "service %s: done\n", action)
		if action == "install" {
			fmt.Fprintln(stdout, "next: transcode-worker service start")
		}
		return exitOK
	default:
		fmt.Fprintf(stderr, "unknown service action %q\n", action)
		return exitUsage
	}
}

// resolveServiceConfig picks the config file the service should use and
// makes sure it exists: a service that cannot find its config would just
// crash-loop.
func resolveServiceConfig(explicit string) (string, error) {
	path := explicit
	if path == "" {
		if cfg, err := config.Load(config.LoadOptions{}); err == nil && cfg.Source != "" {
			path = cfg.Source
		} else {
			path = config.DefaultPath()
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(abs); err != nil {
		return "", fmt.Errorf("config file %s not found: create it first with `transcode-worker init --config %s ...`", abs, abs)
	}
	if _, err := config.Load(config.LoadOptions{Path: abs}); err != nil {
		return "", fmt.Errorf("config file %s is not valid: %w", abs, err)
	}
	return abs, nil
}

var driveLetter = regexp.MustCompile(`^[A-Za-z]:`)

// warnWindowsNAS explains the classic Windows trap: services cannot see
// mapped drives and reach SMB shares as the computer account.
func warnWindowsNAS(configPath, username string, stderr io.Writer) {
	cfg, err := config.Load(config.LoadOptions{Path: configPath})
	if err != nil {
		return
	}
	if driveLetter.MatchString(cfg.NASMountPath) {
		fmt.Fprintf(stderr, "WARNING: nas_mount_path %q is a drive letter. Windows services cannot see mapped drives.\n"+
			"         Use the UNC path instead, e.g. \\\\NAS\\media\n", cfg.NASMountPath)
	}
	if strings.HasPrefix(cfg.NASMountPath, `\\`) && username == "" {
		fmt.Fprintln(stderr, "NOTE: the service runs as LocalSystem, which reaches SMB shares as the computer account.\n"+
			"      If the share needs a login, reinstall with --username .\\YOURUSER --password ... (or set it in services.msc > Log On).")
	}
}

// servicePath is the current PATH plus extra directories, de-duplicated.
func servicePath(extra ...string) string {
	seen := map[string]bool{}
	var out []string
	for _, d := range append(filepath.SplitList(os.Getenv("PATH")), extra...) {
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return strings.Join(out, string(os.PathListSeparator))
}

func isPermissionError(err error) bool {
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "permission denied") || strings.Contains(s, "access is denied") || strings.Contains(s, "access denied")
}
