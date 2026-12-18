package harness

import (
	"strings"

	"github.com/shirou/gopsutil/v4/process"
)

// ProcInfo is a process found by FindProcesses.
type ProcInfo struct {
	PID     int32
	Cmdline string
}

// FindProcesses lists live processes (zombies excluded) whose command line
// contains any of markers, typically worker scratch dirs: after a run, any
// match is an orphaned ffmpeg.
func FindProcesses(markers []string, excludePIDs ...int) ([]ProcInfo, error) {
	procs, err := process.Processes()
	if err != nil {
		return nil, err
	}
	skip := map[int32]bool{}
	for _, p := range excludePIDs {
		skip[int32(p)] = true
	}
	var out []ProcInfo
	for _, p := range procs {
		if skip[p.Pid] {
			continue
		}
		cl, err := p.Cmdline()
		if err != nil || cl == "" {
			continue
		}
		for _, m := range markers {
			if m != "" && strings.Contains(cl, m) {
				if st, err := p.Status(); err == nil && len(st) > 0 && st[0] == process.Zombie {
					break
				}
				out = append(out, ProcInfo{PID: p.Pid, Cmdline: cl})
				break
			}
		}
	}
	return out, nil
}

// KillProcesses kills the given processes (best effort; cleanup after a failed run).
func KillProcesses(ps []ProcInfo) {
	for _, pi := range ps {
		if p, err := process.NewProcess(pi.PID); err == nil {
			_ = p.Kill()
		}
	}
}
