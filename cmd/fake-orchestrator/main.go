// Command fake-orchestrator is an in-memory orchestrator for transcode-worker.
// Use it to try workers at home before you have a real orchestrator, for
// demos, and in the Docker home lab. Jobs live in memory only.
//
//	fake-orchestrator --addr :8080 --nas /mnt/nas
//
// Then point workers at it (WORKER_ORCHESTRATOR_URL=http://<this-pc>:8080),
// open http://<this-pc>:8080/ and add a job from the dashboard, or:
//
//	curl -X POST localhost:8080/admin/jobs/quick \
//	     -d '{"source":"movies/holiday.mkv","renditions":["1080p","720p","480p"]}'
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/test/fakeorch"
)

func main() {
	os.Exit(run())
}

func run() int {
	fs := flag.NewFlagSet("fake-orchestrator", flag.ContinueOnError)
	addr := fs.String("addr", ":8080", "listen address")
	nas := fs.String("nas", "", "NAS share root as seen by this machine (enables output verification and the source picker)")
	lease := fs.Duration("lease", 30*time.Second, "requeue a job when its worker has not synced for this long")
	maxAttempts := fs.Int("max-attempts", 5, "failed attempts before a job is declared dead")
	token := fs.String("token", "", "require this bearer token from workers (WORKER_AUTH_TOKEN)")
	logFormat := fs.String("log-format", "text", "log format: text|json")
	logLevel := fs.String("log-level", "info", "log level: debug|info|warn|error")
	syncInterval := fs.Int("sync-interval", 0, "if > 0, tell workers to sync every N seconds")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: fake-orchestrator [flags]\n\nIn-memory orchestrator for transcode-worker (jobs are lost on exit).\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		fmt.Fprintln(os.Stderr, "invalid --log-level:", err)
		return 2
	}
	hopts := &slog.HandlerOptions{Level: level}
	var logger *slog.Logger
	switch *logFormat {
	case "text":
		logger = slog.New(slog.NewTextHandler(os.Stderr, hopts))
	case "json":
		logger = slog.New(slog.NewJSONHandler(os.Stderr, hopts))
	default:
		fmt.Fprintln(os.Stderr, "invalid --log-format (text|json):", *logFormat)
		return 2
	}

	if *nas != "" {
		abs, err := filepath.Abs(*nas)
		if err == nil {
			var st os.FileInfo
			if st, err = os.Stat(abs); err == nil && !st.IsDir() {
				err = errors.New("not a directory")
			}
		}
		if err != nil {
			logger.Error("invalid --nas", "path", *nas, "error", err)
			return 2
		}
		*nas = abs
	}

	srv := fakeorch.New(fakeorch.Options{
		LeaseTimeout:    *lease,
		MaxAttempts:     *maxAttempts,
		AuthToken:       *token,
		NASRoot:         *nas,
		SyncIntervalSec: *syncInterval,
		Logger:          logger,
	})
	defer srv.Close()

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		logger.Error("cannot listen", "addr", *addr, "error", err)
		return 1
	}
	hs := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelDebug),
	}

	logger.Info("fake orchestrator listening", "addr", ln.Addr().String(), "nas", *nas,
		"lease", lease.String(), "max_attempts", *maxAttempts, "auth", *token != "")
	for _, u := range lanURLs(ln.Addr()) {
		logger.Info("reachable at", "url", u, "dashboard", u+"/", "worker_env", "WORKER_ORCHESTRATOR_URL="+u)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()

	select {
	case err := <-errc:
		logger.Error("server stopped", "error", err)
		return 1
	case <-ctx.Done():
	}
	stop() // a second signal kills the process immediately
	logger.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		logger.Warn("forced shutdown", "error", err)
	}
	return 0
}

// lanURLs lists http://IP:port URLs this server can be reached at.
func lanURLs(a net.Addr) []string {
	tcp, ok := a.(*net.TCPAddr)
	if !ok {
		return nil
	}
	port := tcp.Port
	if !tcp.IP.IsUnspecified() {
		return []string{fmt.Sprintf("http://%s", net.JoinHostPort(tcp.IP.String(), fmt.Sprint(port)))}
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, ad := range addrs {
		ipn, ok := ad.(*net.IPNet)
		if !ok || ipn.IP.IsLoopback() || ipn.IP.To4() == nil || ipn.IP.IsLinkLocalUnicast() {
			continue
		}
		out = append(out, fmt.Sprintf("http://%s", net.JoinHostPort(ipn.IP.String(), fmt.Sprint(port))))
	}
	if len(out) == 0 {
		out = append(out, fmt.Sprintf("http://localhost:%d", port))
	}
	return out
}
