// Command transcode-worker turns a computer into a transcoding worker for a
// home media server. See `transcode-worker help`.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ArthurCRodrigues/transcode-worker/internal/config"
	"github.com/ArthurCRodrigues/transcode-worker/internal/version"
)

// Exit codes.
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

const usageText = `transcode-worker: distributed video transcoding for your home.

Usage:
  transcode-worker [run] [flags]        run the worker in the foreground (default)
  transcode-worker init  [flags]        write a config file
  transcode-worker check [flags]        diagnose this machine's setup (run this first!)
  transcode-worker probe [--json]       show which encoders really work here
  transcode-worker service <action>     install|uninstall|start|stop|restart|status
  transcode-worker version              print version information

Common flags:
  --config PATH          config file (default: searched in standard locations)
  --orchestrator URL     orchestrator URL, or "auto" to discover it on the LAN
  --nas PATH             where the NAS share is mounted on this machine
  --worker-id ID         name shown on the orchestrator (default: hostname)
  --log-level LEVEL      debug|info|warn|error
  --log-format FORMAT    text|json

Quick start (Linux/macOS; on Windows run an Administrator terminal without sudo):
  sudo transcode-worker init --orchestrator http://192.168.1.10:8080 --nas /mnt/nas
  sudo transcode-worker check
  sudo transcode-worker service install && sudo transcode-worker service start

Every config key can also be set with an environment variable WORKER_<KEY>,
for example WORKER_NAS_MOUNT_PATH=/mnt/nas. Docs: https://github.com/ArthurCRodrigues/transcode-worker
`

func main() {
	os.Exit(dispatch(os.Args[1:], os.Stdout, os.Stderr))
}

func dispatch(args []string, stdout, stderr io.Writer) int {
	cmd := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "run":
		return cmdRun(args, stderr)
	case "init":
		return cmdInit(args, stdout, stderr)
	case "check", "doctor":
		return cmdCheck(args, stdout, stderr)
	case "probe":
		return cmdProbe(args, stdout, stderr)
	case "service":
		return cmdService(args, stdout, stderr)
	case "version":
		fmt.Fprintln(stdout, version.String())
		return exitOK
	case "help":
		fmt.Fprint(stdout, usageText)
		return exitOK
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", cmd, usageText)
		return exitUsage
	}
}

// commonFlags are accepted by every command that loads configuration.
type commonFlags struct {
	configPath   string
	orchestrator string
	nas          string
	workerID     string
	logLevel     string
	logFormat    string
}

func (c *commonFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&c.configPath, "config", "", "config file path")
	fs.StringVar(&c.orchestrator, "orchestrator", "", `orchestrator URL or "auto"`)
	fs.StringVar(&c.nas, "nas", "", "NAS mount path on this machine")
	fs.StringVar(&c.workerID, "worker-id", "", "worker id (default: hostname)")
	fs.StringVar(&c.logLevel, "log-level", "", "debug|info|warn|error")
	fs.StringVar(&c.logFormat, "log-format", "", "text|json")
}

// overrides maps flags onto the env var names the config loader understands,
// so flags win over env vars, which win over the config file.
func (c *commonFlags) overrides() map[string]string {
	m := map[string]string{}
	set := func(k, v string) {
		if v != "" {
			m[k] = v
		}
	}
	set("WORKER_ORCHESTRATOR_URL", c.orchestrator)
	set("WORKER_NAS_MOUNT_PATH", c.nas)
	set("WORKER_WORKER_ID", c.workerID)
	set("WORKER_LOG_LEVEL", c.logLevel)
	set("WORKER_LOG_FORMAT", c.logFormat)
	return m
}

// load reads the configuration with flag overrides applied.
func (c *commonFlags) load() (*config.Config, error) {
	ov := c.overrides()
	return config.Load(config.LoadOptions{
		Path: c.configPath,
		Getenv: func(k string) string {
			if v, ok := ov[k]; ok {
				return v
			}
			return os.Getenv(k)
		},
	})
}

// newFlagSet builds a FlagSet that prints errors to stderr and never exits.
func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// parseFlags parses and maps flag errors to exit codes (-h is not an error).
func parseFlags(fs *flag.FlagSet, args []string) (code int, ok bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK, false
		}
		return exitUsage, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(fs.Output(), "unexpected argument %q\n", fs.Arg(0))
		return exitUsage, false
	}
	return exitOK, true
}
