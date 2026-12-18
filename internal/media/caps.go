package media

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/procutil"
)

// hwFamilies lists hardware encoder families in order of preference.
var hwFamilies = []string{"nvenc", "qsv", "videotoolbox", "amf", "vaapi", "v4l2m2m"}

// softwareEncoders maps a codec family to its software encoder.
var softwareEncoders = map[string]string{"h264": "libx264", "hevc": "libx265"}

// codecFamilies lists the supported codec families.
var codecFamilies = []string{"h264", "hevc"}

// encoderInfo splits an allow-listed encoder name into its codec family and
// hardware family ("" for software). ok is false for anything else.
func encoderInfo(enc string) (codec, hw string, ok bool) {
	for c, sw := range softwareEncoders {
		if enc == sw {
			return c, "", true
		}
	}
	c, h, found := strings.Cut(enc, "_")
	if !found || !slices.Contains(codecFamilies, c) || !slices.Contains(hwFamilies, h) {
		return "", "", false
	}
	return c, h, true
}

// isHardware reports whether enc is an allow-listed hardware encoder.
func isHardware(enc string) bool {
	_, hw, ok := encoderInfo(enc)
	return ok && hw != ""
}

// candidates returns the encoders of a codec family, best first.
func candidates(codec string) []string {
	out := make([]string, 0, len(hwFamilies)+1)
	for _, hw := range hwFamilies {
		out = append(out, codec+"_"+hw)
	}
	return append(out, softwareEncoders[codec])
}

// Has reports whether encoder was verified.
func (c *Capabilities) Has(encoder string) bool {
	return c != nil && slices.Contains(c.Encoders, encoder)
}

// SelectEncoder maps an Output.Codec (family "h264"/"hevc" or a specific
// encoder) to an encoder this machine can run. Preference for a family:
// nvenc > qsv > videotoolbox > amf > vaapi > v4l2m2m > software.
// fallback is true when a specific requested encoder was substituted.
//
// An unknown codec is a job error (not retryable); a known codec this
// machine cannot encode is retryable, since another worker may be able to.
func SelectEncoder(requested string, caps *Capabilities, allowFallback bool) (encoder string, fallback bool, err error) {
	want, err := normalizeCodec(requested)
	if err != nil {
		return "", false, &JobError{Retryable: false, Msg: err.Error()}
	}
	best := func(codec string) string {
		for _, e := range candidates(codec) {
			if caps.Has(e) {
				return e
			}
		}
		return ""
	}
	if slices.Contains(codecFamilies, want) {
		if e := best(want); e != "" {
			return e, false, nil
		}
		return "", false, &JobError{Retryable: true, Msg: fmt.Sprintf("no working %s encoder on this worker", want)}
	}
	if caps.Has(want) {
		return want, false, nil
	}
	if !allowFallback {
		return "", false, &JobError{Retryable: true, Msg: fmt.Sprintf("encoder %s is not available on this worker (encoder fallback disabled)", want)}
	}
	codec, _, _ := encoderInfo(want)
	if e := best(codec); e != "" {
		return e, true, nil
	}
	return "", false, &JobError{Retryable: true, Msg: fmt.Sprintf("encoder %s is not available on this worker and there is no other %s encoder", want, codec)}
}

// softwareFallback returns the software encoder replacing a hardware one,
// or "" when enc is not hardware or no software encoder was verified.
func softwareFallback(enc string, caps *Capabilities) string {
	codec, hw, ok := encoderInfo(enc)
	if !ok || hw == "" || !caps.Has(softwareEncoders[codec]) {
		return ""
	}
	return softwareEncoders[codec]
}

// ===== Detection =====

const (
	defaultTestTimeout = 15 * time.Second
	maxParallelTests   = 4
)

// DetectCapabilities lists ffmpeg's encoders, then proves each candidate
// hardware encoder works with a tiny test encode (in parallel, with timeouts).
// Errors only when ffmpeg itself cannot be run.
//
// Software encoders (libx264, libx265) are trusted when listed. Hardware
// encoders are listed by most builds whether or not the machine has the
// hardware and drivers, so a listed one is only used once it has encoded.
func DetectCapabilities(ctx context.Context, o ProbeOptions) (*Capabilities, error) {
	if o.FFmpegPath == "" {
		o.FFmpegPath = "ffmpeg"
	}
	if o.VAAPIDevice == "" {
		o.VAAPIDevice = defaultVAAPIDevice
	}
	if o.Timeout <= 0 {
		o.Timeout = defaultTestTimeout
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	allowed, err := parseHWAccel(o.HWAccel)
	if err != nil {
		log.Warn("ignoring invalid hwaccel setting", "hwaccel", o.HWAccel, "err", err)
	}

	verCtx, cancel := context.WithTimeout(ctx, o.Timeout)
	out, tail, err := runCapture(verCtx, o.FFmpegPath, []string{"-hide_banner", "-version"}, procutil.PriorityNormal, 64<<10)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("run %s -version: %w%s", o.FFmpegPath, err, tailSuffix(tail))
	}
	caps := &Capabilities{FFmpegVersion: parseFFmpegVersion(out)}

	encCtx, cancel := context.WithTimeout(ctx, o.Timeout)
	out, tail, err = runCapture(encCtx, o.FFmpegPath, []string{"-hide_banner", "-encoders"}, procutil.PriorityNormal, 1<<20)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("run %s -encoders: %w%s", o.FFmpegPath, err, tailSuffix(tail))
	}
	listed := parseEncoderList(out)

	var hwTests []string
	for _, enc := range listed {
		_, hw, ok := encoderInfo(enc)
		switch {
		case !ok:
		case hw == "":
			caps.Encoders = append(caps.Encoders, enc)
		case allowed(hw):
			hwTests = append(hwTests, enc)
		default:
			log.Debug("hardware encoder disabled by hwaccel setting", "encoder", enc)
		}
	}

	// Test-encode hardware candidates in parallel, a few at a time.
	type verdict struct {
		enc string
		err error
	}
	results := make([]verdict, len(hwTests))
	sem := make(chan struct{}, maxParallelTests)
	var wg sync.WaitGroup
	for i, enc := range hwTests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = verdict{enc, testEncode(ctx, o, enc)}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var rejected []string
	for _, r := range results {
		if r.err != nil {
			rejected = append(rejected, r.enc)
			log.Debug("hardware encoder rejected", "encoder", r.enc, "err", r.err)
			continue
		}
		log.Debug("hardware encoder verified", "encoder", r.enc)
		caps.Encoders = append(caps.Encoders, r.enc)
	}
	slices.Sort(caps.Encoders)
	caps.HWAccels, caps.Tags = deriveTags(caps.Encoders, runtime.NumCPU())
	log.Info("encoder capabilities", "ffmpeg", caps.FFmpegVersion, "encoders", caps.Encoders,
		"hwaccels", caps.HWAccels, "rejected", rejected)
	return caps, nil
}

// parseHWAccel turns config.HWAccel ("auto" | "none" | "nvenc,vaapi") into a
// predicate over hardware families. Unknown names are reported but the
// valid ones still apply.
func parseHWAccel(s string) (func(string) bool, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "", "auto", "all":
		return func(string) bool { return true }, nil
	case "none", "off", "software":
		return func(string) bool { return false }, nil
	}
	set := map[string]bool{}
	var bad []string
	for _, f := range strings.Split(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if slices.Contains(hwFamilies, f) {
			set[f] = true
		} else {
			bad = append(bad, f)
		}
	}
	var err error
	if len(bad) > 0 {
		err = fmt.Errorf("unknown hardware families %v (known: %v)", bad, hwFamilies)
	}
	return func(f string) bool { return set[f] }, err
}

// testEncode encodes a few frames of a synthetic clip with enc.
func testEncode(ctx context.Context, o ProbeOptions, enc string) error {
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	_, tail, err := runCapture(ctx, o.FFmpegPath, testEncodeArgs(enc, o.VAAPIDevice), procutil.PriorityNormal, 0)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("test encode timed out after %v", o.Timeout)
		}
		return fmt.Errorf("%w%s", err, tailSuffix(tail))
	}
	return nil
}

// testEncodeArgs builds the test-encode command for enc. The upload/format
// chain matches what the real plan uses for the same hardware family.
func testEncodeArgs(enc, vaapiDevice string) []string {
	_, hw, _ := encoderInfo(enc)
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error"}
	if hw == "vaapi" {
		args = append(args, "-vaapi_device", vaapiDevice)
	}
	args = append(args, "-f", "lavfi", "-i", "color=black:s=256x256:r=25:d=0.2",
		"-frames:v", "5", "-vf", pixelChain(hw), "-c:v", enc, "-f", "null", "-")
	return args
}

// parseFFmpegVersion extracts "8.1.3" from "ffmpeg version 8.1.3 Copyright ...".
func parseFFmpegVersion(out []byte) string {
	line, _, _ := bytes.Cut(out, []byte("\n"))
	f := strings.Fields(string(line))
	if len(f) < 3 || f[0] != "ffmpeg" || f[1] != "version" {
		return "unknown"
	}
	v := f[2]
	if len(v) > 1 && v[0] == 'n' && v[1] >= '0' && v[1] <= '9' {
		v = v[1:] // release tags from git builds: "n7.1"
	}
	return v
}

// parseEncoderList returns the video encoder names in `ffmpeg -encoders`
// output (lines like " V....D libx264   libx264 H.264 ...").
func parseEncoderList(out []byte) []string {
	var encs []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 4096), 64<<10)
	started := false
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if !started {
			started = len(f) == 1 && strings.HasPrefix(f[0], "---")
			continue
		}
		if len(f) >= 2 && len(f[0]) == 6 && f[0][0] == 'V' {
			encs = append(encs, f[1])
		}
	}
	return encs
}

// deriveTags computes HWAccels and the flat capability tag list.
func deriveTags(encoders []string, numCPU int) (hwaccels, tags []string) {
	set := map[string]bool{"480p": true, "720p": true, "1080p": true}
	hwSet := map[string]bool{}
	for _, enc := range encoders {
		codec, hw, ok := encoderInfo(enc)
		if !ok {
			continue
		}
		set[enc], set[codec] = true, true
		if hw != "" {
			set[hw], hwSet[hw] = true, true
		}
	}
	// 4K needs real horsepower: a hardware encoder (except the Raspberry
	// Pi class v4l2m2m ones, which top out at 1080p) or plenty of cores.
	for hw := range hwSet {
		if hw != "v4l2m2m" {
			set["4k"] = true
		}
	}
	if numCPU >= 8 {
		set["4k"] = true
	}
	for _, f := range hwFamilies {
		if hwSet[f] {
			hwaccels = append(hwaccels, f)
		}
	}
	for t := range set {
		tags = append(tags, t)
	}
	slices.Sort(tags)
	return hwaccels, tags
}

func tailSuffix(tail string) string {
	if tail == "" {
		return ""
	}
	return ": " + tail
}
