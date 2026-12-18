// Command chaosffmpeg is an ffmpeg shim for the chaos tests. Workers are
// pointed at it with WORKER_FFMPEG_PATH; it runs the real ffmpeg with the same
// arguments and, with seeded probabilities, injects the failures real encoders
// produce:
//
//   - crash: the encoder dies mid-encode (child killed, exit 1, after a random delay)
//   - hang:  the encoder stops making progress and ignores SIGTERM (child
//     SIGSTOPped on Unix, progress no longer forwarded): exercises the
//     worker's stall watchdog and its escalation to a hard kill of the tree
//   - exit:  immediate failure with an error on stderr, before any work
//
// Only HLS encodes are faulted (args with "-f hls" or an .m3u8 output);
// capability probes (-version, -encoders, test encodes to -f null, ...) always
// pass through, so workers can start.
//
// Configuration (environment):
//
//	CHAOS_REAL_FFMPEG     real ffmpeg (default: first "ffmpeg" on PATH that is not this binary)
//	CHAOS_FFMPEG_SEED     uint64 seed
//	CHAOS_FFMPEG_PROFILE  JSON Profile, e.g. {"crash":0.1,"hang":0.05,"exit":0.1}
//	CHAOS_FFMPEG_STATE    state dir: invocation counters, events.log (one JSON
//	                      line per injected fault) and an optional profile.json
//	                      that overrides CHAOS_FFMPEG_PROFILE at runtime (the
//	                      chaos harness rewrites it to switch faults on and off)
//	CHAOS_FFMPEG_STRIP    path prefixes (os.PathListSeparator-separated) removed
//	                      from the args before hashing, so decisions do not depend
//	                      on random temp dir names
//
// Decisions are deterministic: rng = PCG(seed, hash(stripped args) ^ n), where
// n counts previous invocations with the same args.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Profile holds fault probabilities (they must sum to <= 1).
type Profile struct {
	Crash float64 `json:"crash"`
	Hang  float64 `json:"hang"`
	Exit  float64 `json:"exit"`
	// Delay window before a crash/hang strikes. Defaults 100ms..1500ms.
	MinDelayMS int `json:"min_delay_ms,omitempty"`
	MaxDelayMS int `json:"max_delay_ms,omitempty"`
}

func (p Profile) zero() bool { return p.Crash <= 0 && p.Hang <= 0 && p.Exit <= 0 }

// Fault is an injection decision.
type Fault string

// Possible decisions.
const (
	Pass  Fault = "pass"
	Crash Fault = "crash"
	Hang  Fault = "hang"
	Exit  Fault = "exit"
)

// Event is one line of events.log.
type Event struct {
	Time    time.Time `json:"time"`
	Fault   Fault     `json:"fault"`
	DelayMS int64     `json:"delay_ms,omitempty"`
	Key     string    `json:"key"`
	N       int       `json:"n"`
	PID     int       `json:"pid"`
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	real, err := findReal()
	if err != nil {
		fmt.Fprintln(os.Stderr, "chaosffmpeg:", err)
		return 127
	}
	state := os.Getenv("CHAOS_FFMPEG_STATE")
	if state == "" {
		state = filepath.Join(os.TempDir(), "chaosffmpeg")
	}
	if !isEncode(args) {
		return passthrough(real, args)
	}
	prof, err := loadProfile(state)
	if err != nil {
		fmt.Fprintln(os.Stderr, "chaosffmpeg: bad profile:", err)
		return passthrough(real, args)
	}
	if prof.zero() {
		return passthrough(real, args)
	}
	seed, _ := strconv.ParseUint(os.Getenv("CHAOS_FFMPEG_SEED"), 10, 64)
	key := argsKey(args, filepath.SplitList(os.Getenv("CHAOS_FFMPEG_STRIP")))
	n := nextInvocation(state, key)
	fault, delay := Decide(prof, seed, key, n)
	if fault != Pass {
		logEvent(state, Event{Time: time.Now(), Fault: fault, DelayMS: delay.Milliseconds(), Key: fmt.Sprintf("%016x", key), N: n, PID: os.Getpid()})
	}
	switch fault {
	case Exit:
		fmt.Fprintln(os.Stderr, "chaosffmpeg: injected failure (simulated broken encoder)")
		fmt.Fprintln(os.Stderr, "Conversion failed!")
		return 1
	case Crash, Hang:
		return supervise(real, args, fault, delay)
	}
	return passthrough(real, args)
}

// Decide returns the fault for the n-th invocation with args hash key.
func Decide(p Profile, seed, key uint64, n int) (Fault, time.Duration) {
	r := rand.New(rand.NewPCG(seed, key^(uint64(n)*0x9e3779b97f4a7c15)))
	u, ud := r.Float64(), r.Float64()
	lo, hi := p.MinDelayMS, p.MaxDelayMS
	if lo <= 0 {
		lo = 100
	}
	if hi < lo {
		hi = max(lo, 1500)
	}
	delay := time.Duration(lo+int(ud*float64(hi-lo))) * time.Millisecond
	switch {
	case u < p.Crash:
		return Crash, delay
	case u < p.Crash+p.Hang:
		return Hang, delay
	case u < p.Crash+p.Hang+p.Exit:
		return Exit, 0
	}
	return Pass, 0
}

// isEncode reports whether this is an HLS encode (the only thing we fault).
func isEncode(args []string) bool {
	hls := false
	for i, a := range args {
		switch a {
		case "-version", "-encoders", "-decoders", "-hwaccels", "-codecs", "-formats", "-filters", "-h", "-help", "--help", "-buildconf":
			return false
		}
		if a == "-f" && i+1 < len(args) && args[i+1] == "hls" {
			hls = true
		}
		if strings.HasSuffix(strings.ToLower(a), ".m3u8") && (i == 0 || !strings.HasPrefix(args[i-1], "-hls")) {
			hls = true
		}
	}
	return hls
}

func argsKey(args, strip []string) uint64 {
	h := fnv.New64a()
	for _, a := range args {
		for _, s := range strip {
			if s != "" {
				a = strings.ReplaceAll(a, s, "")
			}
		}
		_, _ = io.WriteString(h, a)
		_, _ = h.Write([]byte{0})
	}
	return h.Sum64()
}

func loadProfile(state string) (Profile, error) {
	var p Profile
	data, err := os.ReadFile(filepath.Join(state, "profile.json"))
	if errors.Is(err, os.ErrNotExist) {
		data = []byte(os.Getenv("CHAOS_FFMPEG_PROFILE"))
	} else if err != nil {
		return p, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return p, nil
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, err
	}
	if p.Crash < 0 || p.Hang < 0 || p.Exit < 0 || p.Crash+p.Hang+p.Exit > 1 {
		return Profile{}, fmt.Errorf("probabilities must be >= 0 and sum to <= 1: %+v", p)
	}
	return p, nil
}

// nextInvocation returns how many times these args were seen before (and
// records this one). One worker runs one ffmpeg at a time, so a plain
// read-modify-write is enough.
func nextInvocation(state string, key uint64) int {
	_ = os.MkdirAll(state, 0o755)
	p := filepath.Join(state, fmt.Sprintf("count-%016x", key))
	n := 0
	if b, err := os.ReadFile(p); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	_ = os.WriteFile(p, []byte(strconv.Itoa(n+1)), 0o644)
	return n
}

func logEvent(state string, e Event) {
	_ = os.MkdirAll(state, 0o755)
	f, err := os.OpenFile(filepath.Join(state, "events.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(e)
	_, _ = f.Write(append(b, '\n'))
}

// findReal locates the real ffmpeg, never returning this binary.
func findReal() (string, error) {
	if p := os.Getenv("CHAOS_REAL_FFMPEG"); p != "" {
		return p, nil
	}
	self, _ := os.Executable()
	selfInfo, _ := os.Stat(self)
	name := "ffmpeg"
	if runtime.GOOS == "windows" {
		name = "ffmpeg.exe"
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, name)
		st, err := os.Stat(cand)
		if err != nil || st.IsDir() {
			continue
		}
		if selfInfo != nil && os.SameFile(st, selfInfo) {
			continue
		}
		return cand, nil
	}
	return "", errors.New("real ffmpeg not found (set CHAOS_REAL_FFMPEG)")
}

// supervise runs ffmpeg as a child and strikes (crash or hang) after delay.
func supervise(real string, args []string, fault Fault, delay time.Duration) int {
	cmd := exec.Command(real, args...)
	cmd.Stdin = os.Stdin
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, "chaosffmpeg:", err)
		return 1
	}
	childAttrs(cmd)
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "chaosffmpeg:", err)
		return 1
	}
	var forward atomic.Bool
	forward.Store(true)
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		buf := make([]byte, 4096)
		for {
			n, err := stdout.Read(buf)
			if n > 0 && forward.Load() {
				_, _ = os.Stdout.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	exited := make(chan struct{})
	go func() {
		<-copied
		_ = cmd.Wait() // the exit status is irrelevant: we fail on purpose
		close(exited)
	}()

	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, termSignals...)
	go watchParent(func() { _ = cmd.Process.Kill() })

	strike := time.NewTimer(delay)
	defer strike.Stop()
	for {
		select {
		case s := <-sigs:
			if fault == Crash {
				_ = cmd.Process.Signal(s) // behave like ffmpeg until we strike
			}
		case <-exited:
			if fault == Crash {
				fmt.Fprintln(os.Stderr, "chaosffmpeg: injected crash at exit (simulated encoder segfault)")
				return 1
			}
			hangForever(sigs)
		case <-strike.C:
			if fault == Crash {
				_ = cmd.Process.Kill()
				fmt.Fprintln(os.Stderr, "chaosffmpeg: injected crash mid-encode (simulated encoder segfault)")
				return 1
			}
			forward.Store(false)
			freeze(cmd.Process)
			fmt.Fprintln(os.Stderr, "chaosffmpeg: injected hang (no more progress, ignoring SIGTERM)")
			hangForever(sigs)
		}
	}
}

// hangForever ignores termination requests; only a hard kill (or the death
// of our parent, see watchParent) ends the process.
func hangForever(sigs <-chan os.Signal) {
	go func() {
		for range sigs {
		}
	}()
	for {
		time.Sleep(time.Hour)
	}
}
