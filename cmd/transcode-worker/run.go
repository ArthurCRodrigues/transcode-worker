package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/agent"
	"github.com/ArthurCRodrigues/transcode-worker/internal/backoff"
	"github.com/ArthurCRodrigues/transcode-worker/internal/config"
	"github.com/ArthurCRodrigues/transcode-worker/internal/discovery"
	"github.com/ArthurCRodrigues/transcode-worker/internal/keepawake"
	"github.com/ArthurCRodrigues/transcode-worker/internal/media"
	"github.com/ArthurCRodrigues/transcode-worker/internal/orchestrator"
	"github.com/ArthurCRodrigues/transcode-worker/internal/procutil"
	"github.com/ArthurCRodrigues/transcode-worker/internal/store"
	"github.com/ArthurCRodrigues/transcode-worker/internal/sysstats"
	"github.com/ArthurCRodrigues/transcode-worker/internal/version"
	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

func cmdRun(args []string, stderr io.Writer) int {
	var cf commonFlags
	fs := newFlagSet("run", stderr)
	cf.register(fs)
	if code, ok := parseFlags(fs, args); !ok {
		return code
	}
	cfg, err := cf.load()
	if err != nil {
		fmt.Fprintf(stderr, "configuration error: %v\n(run `transcode-worker init` to create a config, or `transcode-worker check` to diagnose)\n", err)
		return exitUsage
	}

	if isWindowsService() {
		return runAsWindowsService(cfg)
	}

	log := newLogger(cfg.LogLevel, cfg.LogFormat, stderr)
	slog.SetDefault(log)

	// First SIGINT/SIGTERM: graceful shutdown. Once it starts, the default
	// signal behaviour is restored, so a second Ctrl-C exits immediately.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	if err := runWorker(ctx, cfg, log); err != nil {
		log.Error("worker stopped with an error", "error", err)
		return exitFailure
	}
	return exitOK
}

// runWorker wires the real implementations into the agent and runs it until ctx is done.
func runWorker(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	// Keep the Go heap small on low-memory machines (the worker itself needs
	// a few MB; ffmpeg is a separate process). GOMEMLIMIT still wins.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(64 << 20)
	}
	log.Info("starting", "version", version.Version, "worker_id", cfg.WorkerID,
		"orchestrator", cfg.OrchestratorURL, "nas", cfg.NASMountPath, "config", cfgSource(cfg))

	if err := os.MkdirAll(cfg.TempDir, 0o755); err != nil {
		return fmt.Errorf("create temp_dir: %w", err)
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("create state_dir: %w", err)
	}
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		if errors.Is(err, store.ErrLocked) {
			return fmt.Errorf("another transcode-worker is already running on this machine (state dir %s): %w", cfg.StateDir, err)
		}
		return fmt.Errorf("open state dir: %w", err)
	}
	defer st.Close()

	baseURL := cfg.OrchestratorURL
	if baseURL == "auto" {
		if baseURL, err = discoverOrchestrator(ctx, log); err != nil {
			return nil // ctx cancelled while searching: a clean shutdown
		}
	}
	client, err := orchestrator.New(orchestrator.Options{
		BaseURL:   baseURL,
		WorkerID:  cfg.WorkerID,
		AuthToken: cfg.AuthToken,
		UserAgent: version.UserAgent(),
		Logger:    log,
	})
	if err != nil {
		return err
	}
	if cfg.OrchestratorURL == "auto" {
		go rediscover(ctx, client, log)
	}

	prio, err := procutil.ParsePriority(cfg.Priority)
	if err != nil {
		return err
	}
	mediaOpts := media.Options{
		FFmpegPath:       cfg.FFmpegPath,
		FFprobePath:      cfg.FFprobePath,
		TempDir:          cfg.TempDir,
		Priority:         prio,
		MaxThreads:       cfg.MaxThreads,
		X264Preset:       cfg.X264Preset,
		VAAPIDevice:      cfg.VAAPIDevice,
		EncoderFallback:  cfg.EncoderFallback,
		MinFreeDiskBytes: cfg.MinFreeDiskMB << 20,
		StallTimeout:     cfg.StallTimeout.Std(),
		DiskFree:         sysstats.DiskFreeBytes,
		WorkerID:         cfg.WorkerID,
		Logger:           log,
	}
	scratch := media.New(mediaOpts, &media.Capabilities{})
	monitor := sysstats.New(cfg.BusyCPUPercent, cfg.BusyRAMPercent)
	host := sysstats.Host(ctx)

	env := agent.Env{
		Client: client,
		Store:  st,
		DetectCapabilities: func(ctx context.Context) (*media.Capabilities, error) {
			return media.DetectCapabilities(ctx, probeOptions(cfg, log))
		},
		NewTranscoder: func(caps *media.Capabilities) agent.Transcoder { return media.New(mediaOpts, caps) },
		Resolve:       func(job *protocol.Job) (*media.ResolvedJob, error) { return media.Resolve(job, cfg.NASMountPath) },
		SampleStats:   monitor.Sample,
		CheckNAS: func(ctx context.Context, write bool) error {
			return sysstats.CheckDir(ctx, cfg.NASMountPath, write, 5*time.Second)
		},
		KillOrphan: procutil.KillOrphan,
		RemoveLeftovers: func(destDirs []string, jobID string) error {
			return media.RemovePublishLeftovers(destDirs, media.PublishKey(jobID, cfg.WorkerID))
		},
		CleanupScratch: func() error { return scratch.CleanupOrphans() },
		Info: protocol.WorkerInfo{
			Version:    version.Version,
			OS:         runtime.GOOS,
			Arch:       runtime.GOARCH,
			Hostname:   host.Hostname,
			CPUCores:   host.CPUCores,
			RAMTotalMB: host.RAMTotalMB,
		},
		Logger: log,
	}
	if cfg.PreventSleep {
		env.KeepAwake = keepawake.Acquire
	}
	return agent.New(env, agent.Settings{
		WorkerID:     cfg.WorkerID,
		SyncInterval: cfg.SyncInterval.Std(),
	}).Run(ctx)
}

func probeOptions(cfg *config.Config, log *slog.Logger) media.ProbeOptions {
	return media.ProbeOptions{
		FFmpegPath:  cfg.FFmpegPath,
		VAAPIDevice: cfg.VAAPIDevice,
		HWAccel:     cfg.HWAccel,
		Logger:      log,
	}
}

// discoverOrchestrator searches the LAN until an orchestrator answers or ctx ends.
func discoverOrchestrator(ctx context.Context, log *slog.Logger) (string, error) {
	log.Info("looking for the orchestrator on the local network (mDNS " + discovery.ServiceType + ")")
	retry := backoff.New(2*time.Second, time.Minute)
	for {
		u, err := discovery.Lookup(ctx, 5*time.Second)
		if err == nil {
			log.Info("found the orchestrator", "url", u)
			return u, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		wait := retry.Next()
		log.Warn("orchestrator not found yet; is it running and advertised? retrying", "error", err, "retry_in", wait.Round(time.Second))
		if backoff.Sleep(ctx, wait) != nil {
			return "", ctx.Err()
		}
	}
}

// rediscover follows the orchestrator if its address changes (DHCP, NAS replaced).
func rediscover(ctx context.Context, client *orchestrator.Client, log *slog.Logger) {
	t := time.NewTicker(2 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		u, err := discovery.Lookup(ctx, 5*time.Second)
		if err != nil || u == client.BaseURL() {
			continue
		}
		if err := client.SetBaseURL(u); err == nil {
			log.Info("orchestrator moved; following it", "url", u)
		}
	}
}

func cfgSource(cfg *config.Config) string {
	if cfg.Source == "" {
		return "(environment only)"
	}
	return cfg.Source
}
