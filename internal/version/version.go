// Package version holds build metadata, injected at link time:
//
//	go build -ldflags "-X github.com/ArthurCRodrigues/transcode-worker/internal/version.Version=v1.2.3"
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// Set via -ldflags -X at build time.
var (
	Version = "dev"
	Commit  = ""
	Date    = ""
)

func init() {
	if Commit != "" {
		return
	}
	// Fall back to VCS info stamped by `go build` for local builds.
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				Commit = s.Value
				if len(Commit) > 12 {
					Commit = Commit[:12]
				}
			case "vcs.time":
				Date = s.Value
			}
		}
		if Version == "dev" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			Version = bi.Main.Version
		}
	}
}

// UserAgent is sent on every HTTP request to the orchestrator.
func UserAgent() string {
	return fmt.Sprintf("transcode-worker/%s (%s/%s)", Version, runtime.GOOS, runtime.GOARCH)
}

// String is a one-line human description.
func String() string {
	s := fmt.Sprintf("transcode-worker %s %s/%s %s", Version, runtime.GOOS, runtime.GOARCH, runtime.Version())
	if Commit != "" {
		s += " commit " + Commit
	}
	if Date != "" {
		s += " built " + Date
	}
	return s
}
