package config

import (
	"os"
	"path/filepath"
	"runtime"
)

const appName = "transcode-worker"

// platform captures everything the per-OS path rules depend on, so the rules
// for every OS can be unit-tested on any OS.
type platform struct {
	goos   string
	getenv func(string) string
	home   string // "" if unknown
	root   bool   // running as root (Unix)
	exeDir string // directory of the executable, "" if unknown
	cwd    string // "" if unknown
}

func currentPlatform() platform {
	p := platform{goos: runtime.GOOS, getenv: os.Getenv, root: os.Geteuid() == 0}
	p.home, _ = os.UserHomeDir()
	p.cwd, _ = os.Getwd()
	if exe, err := os.Executable(); err == nil {
		p.exeDir = filepath.Dir(exe)
	}
	return p
}

func (p platform) isBSD() bool {
	switch p.goos {
	case "freebsd", "openbsd", "netbsd", "dragonfly":
		return true
	}
	return false
}

// programData is %ProgramData% on Windows (C:\ProgramData if unset).
func (p platform) programData() string {
	if d := p.getenv("ProgramData"); d != "" {
		return d
	}
	return `C:\ProgramData`
}

// xdg returns $<env> if it is an absolute path, else ~/<fallback>, else "".
func (p platform) xdg(env, fallback string) string {
	if d := p.getenv(env); d != "" && filepath.IsAbs(d) {
		return d
	}
	if p.home != "" {
		return filepath.Join(p.home, fallback)
	}
	return ""
}

func (p platform) macAppSupport() string {
	if p.home == "" {
		return ""
	}
	return filepath.Join(p.home, "Library", "Application Support", appName)
}

func (p platform) searchPaths() []string {
	var out []string
	add := func(dir string) {
		if dir == "" {
			return
		}
		f := filepath.Join(dir, "config.yml")
		for _, have := range out {
			if have == f {
				return
			}
		}
		out = append(out, f)
	}
	// ./config.yml first everywhere: that is where the old worker looked.
	if p.cwd != "" {
		add(p.cwd)
	} else {
		out = append(out, "config.yml")
	}
	switch p.goos {
	case "windows":
		// Services start in C:\Windows\System32, so also look next to the binary.
		add(p.exeDir)
		add(filepath.Join(p.programData(), appName))
	case "darwin", "ios":
		add(p.macAppSupport())
		add(filepath.Join("/usr/local/etc", appName))
		add(filepath.Join("/etc", appName))
	default: // Linux and other Unix
		if d := p.xdg("XDG_CONFIG_HOME", ".config"); d != "" {
			add(filepath.Join(d, appName))
		}
		if p.isBSD() {
			add(filepath.Join("/usr/local/etc", appName))
		}
		add(filepath.Join("/etc", appName))
	}
	return out
}

func (p platform) defaultPath() string {
	var dir string
	switch {
	case p.goos == "windows":
		dir = filepath.Join(p.programData(), appName)
	case p.goos == "darwin" || p.goos == "ios":
		dir = p.macAppSupport()
		if p.root || dir == "" {
			dir = filepath.Join("/usr/local/etc", appName)
		}
	case p.isBSD() && p.root:
		dir = filepath.Join("/usr/local/etc", appName)
	default:
		dir = filepath.Join("/etc", appName)
		if !p.root {
			if d := p.xdg("XDG_CONFIG_HOME", ".config"); d != "" {
				dir = filepath.Join(d, appName)
			}
		}
	}
	return filepath.Join(dir, "config.yml")
}

func (p platform) defaultStateDir() string {
	switch {
	case p.goos == "windows":
		return filepath.Join(p.programData(), appName)
	case p.goos == "darwin" || p.goos == "ios":
		if d := p.macAppSupport(); d != "" && !p.root {
			return d
		}
		return filepath.Join("/Library", "Application Support", appName)
	}
	sys := filepath.Join("/var/lib", appName)
	if p.isBSD() {
		sys = filepath.Join("/var/db", appName)
	}
	if p.root {
		return sys
	}
	if d := p.xdg("XDG_STATE_HOME", filepath.Join(".local", "state")); d != "" {
		return filepath.Join(d, appName)
	}
	return sys
}

// SearchPaths lists candidate config files in priority order for this OS.
//
//	Linux/BSD: ./config.yml, $XDG_CONFIG_HOME (~/.config)/transcode-worker/config.yml,
//	           [BSD: /usr/local/etc/transcode-worker/config.yml], /etc/transcode-worker/config.yml
//	macOS:     ./config.yml, ~/Library/Application Support/transcode-worker/config.yml,
//	           /usr/local/etc/transcode-worker/config.yml, /etc/transcode-worker/config.yml
//	Windows:   .\config.yml, config.yml next to the executable,
//	           %ProgramData%\transcode-worker\config.yml
func SearchPaths() []string { return currentPlatform().searchPaths() }

// DefaultPath is where `transcode-worker init` writes the config on this OS:
// the system-wide location when running as root/Administrator-style service
// installs (/etc/transcode-worker, /usr/local/etc/transcode-worker on macOS
// and BSD, %ProgramData%\transcode-worker on Windows), else the per-user one.
func DefaultPath() string { return currentPlatform().defaultPath() }

// DefaultTempDir is <os.TempDir()>/transcode-worker.
func DefaultTempDir() string {
	// On Linux and the BSDs /tmp is often a RAM disk (tmpfs: Fedora, Arch,
	// Debian 13...). Staging a 4K movie there would eat the family PC's memory,
	// so prefer the disk-backed /var/tmp unless TMPDIR says otherwise.
	switch runtime.GOOS {
	case "windows", "darwin", "ios", "android", "plan9":
	default:
		if os.Getenv("TMPDIR") == "" {
			if fi, err := os.Stat("/var/tmp"); err == nil && fi.IsDir() {
				return filepath.Join("/var/tmp", appName)
			}
		}
	}
	return filepath.Join(os.TempDir(), appName)
}

// DefaultStateDir is per-OS: Linux root /var/lib/transcode-worker, Linux user
// $XDG_STATE_HOME/transcode-worker (~/.local/state/...), macOS
// ~/Library/Application Support/transcode-worker (or /Library/... as root),
// Windows %ProgramData%\transcode-worker. BSD root uses /var/db/transcode-worker.
func DefaultStateDir() string { return currentPlatform().defaultStateDir() }
