// Package config loads worker configuration: defaults < YAML file < WORKER_* env vars.
//
// OWNER: agent B (control plane). The exported API below is the contract the
// rest of the code is written against: you may add, but do not rename/remove
// without telling the lead.
//
// Every field of Config is described once, by its struct tags: `yaml` is the
// config-file key (and, upper-cased with a WORKER_ prefix, the env var) and
// `doc` is the one-line comment written by Write. Adding a field therefore
// automatically adds its env var and its line in generated config files.
//
// Values are parsed the same way whether they come from YAML or the
// environment: bools accept true/false/1/0/yes/no/on/off, durations accept
// "10s"/"1m30s" or a bare number of seconds, and an empty value means "use the
// default" for keys that have one.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"
)

// Duration is a time.Duration that unmarshals from YAML/env as either a Go
// duration string ("10s", "1m30s") or a bare integer number of seconds (10).
// It also implements flag.Value, so CLI flags can parse it the same way.
type Duration time.Duration

// Std returns the value as a time.Duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }

// String formats the duration compactly ("5s", "5m", "1h30m").
func (d Duration) String() string {
	s := time.Duration(d).String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}

// ParseDuration parses "10s", "1m30s" or a bare number of seconds ("10", "1.5").
// An empty string is 0.
func ParseDuration(s string) (Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) > math.MaxInt64/float64(time.Second) {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		return Duration(f * float64(time.Second)), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q (use e.g. \"10s\", \"1m30s\" or a number of seconds)", s)
	}
	return Duration(d), nil
}

// Set implements flag.Value.
func (d *Duration) Set(s string) error {
	v, err := ParseDuration(s)
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error { return d.Set(string(b)) }

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// UnmarshalYAML accepts a duration string or a number of seconds. A null
// value leaves the current value untouched.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return errors.New("duration must be a single value")
	}
	if n.Tag == "!!null" {
		return nil
	}
	return d.Set(n.Value)
}

// MarshalYAML writes the compact string form.
func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

// Config is the full worker configuration. YAML keys are the documented
// config-file keys; the env var for a key is WORKER_ + upper(key), e.g.
// WORKER_ORCHESTRATOR_URL, WORKER_NAS_MOUNT_PATH.
type Config struct {
	// OrchestratorURL is "http://host:port" or "auto" to discover it via mDNS
	// (service type _transcode-orch._tcp). Required.
	OrchestratorURL string `yaml:"orchestrator_url" doc:"[required] Orchestrator (NAS) address, e.g. \"http://192.168.1.10:8080\", or \"auto\" to find it on the LAN via mDNS."`
	// WorkerID defaults to the OS hostname.
	WorkerID string `yaml:"worker_id" doc:"Unique name of this worker as shown by the orchestrator."`
	// AuthToken, when set, is sent as "Authorization: Bearer <token>".
	AuthToken string `yaml:"auth_token" doc:"Optional shared secret sent as \"Authorization: Bearer <token>\"."`
	// NASMountPath is where the NAS share is visible on this machine:
	// "/mnt/nas", "/Volumes/media", `\\nas\media`, `Z:\`. Required.
	NASMountPath string `yaml:"nas_mount_path" doc:"[required] Where the NAS share is mounted on this computer: /mnt/nas, /Volumes/media, '\\\\nas\\media' or 'Z:\\'."`
	// TempDir is local scratch space for transcoding (SSD ideally). Default: <os temp>/transcode-worker.
	TempDir string `yaml:"temp_dir" doc:"Local scratch space for transcoding (a fast local disk)."`
	// StateDir holds the durable outbox and job marker. Default: per-OS (see DefaultStateDir).
	StateDir string `yaml:"state_dir" doc:"Small durable state: undelivered results, job-in-progress marker, instance lock."`
	// SyncInterval is the heartbeat / job-poll period. Default 5s. Min 1s.
	SyncInterval Duration `yaml:"sync_interval" doc:"Heartbeat / job poll period, 1s to 5m (\"5s\" or a number of seconds)."`
	// LogLevel: debug|info|warn|error. Default info.
	LogLevel string `yaml:"log_level" doc:"Log verbosity: debug, info, warn or error."`
	// LogFormat: text|json. Default text.
	LogFormat string `yaml:"log_format" doc:"Log format: text or json."`
	// FFmpegPath / FFprobePath default to "ffmpeg"/"ffprobe" (looked up on PATH).
	FFmpegPath  string `yaml:"ffmpeg_path" doc:"ffmpeg executable: a name looked up on PATH or a full path."`
	FFprobePath string `yaml:"ffprobe_path" doc:"ffprobe executable: a name looked up on PATH or a full path."`
	// Priority of ffmpeg: low (default, nice 10 / BELOW_NORMAL) | idle | normal.
	// "low" keeps the family PC responsive while it transcodes.
	Priority string `yaml:"priority" doc:"CPU priority of ffmpeg: low (keeps the PC responsive), idle or normal."`
	// MaxThreads caps ffmpeg threads; 0 = let ffmpeg decide.
	MaxThreads int `yaml:"max_threads" doc:"Cap on ffmpeg threads; 0 lets ffmpeg decide."`
	// HWAccel restricts hardware encoders: "auto" (default) | "none" | a
	// comma-separated list of families: nvenc,qsv,vaapi,videotoolbox,amf,v4l2m2m.
	HWAccel string `yaml:"hwaccel" doc:"Hardware encoders: auto (use any that pass a test encode), none, or a list like \"nvenc,qsv\" (nvenc, qsv, vaapi, videotoolbox, amf, v4l2m2m)."`
	// EncoderFallback lets the worker substitute an encoder of the same codec
	// family when the requested one is unavailable or crashes. Default true.
	EncoderFallback bool `yaml:"encoder_fallback" doc:"Use another encoder of the same codec (e.g. software) when the requested one is unavailable or crashes."`
	// X264Preset for software encodes. Default "veryfast".
	X264Preset string `yaml:"x264_preset" doc:"x264/x265 preset for software encodes: ultrafast ... veryslow."`
	// VAAPIDevice for VAAPI encodes. Default "/dev/dri/renderD128".
	VAAPIDevice string `yaml:"vaapi_device" doc:"Render device used for VAAPI encodes (Linux)."`
	// BusyCPUPercent / BusyRAMPercent: while idle, report BUSY (system_busy)
	// when the machine is above these (someone is gaming). 0 disables. Defaults 85 / 90.
	BusyCPUPercent float64 `yaml:"busy_cpu_percent" doc:"Take no new jobs while total CPU use is above this percentage (someone is using the PC); 0 disables."`
	BusyRAMPercent float64 `yaml:"busy_ram_percent" doc:"Take no new jobs while RAM use is above this percentage; 0 disables."`
	// MinFreeDiskMB is the safety margin kept free in TempDir. Default 1024.
	MinFreeDiskMB uint64 `yaml:"min_free_disk_mb" doc:"Free space (MB) always left in temp_dir."`
	// StallTimeout kills ffmpeg when its progress has not advanced for this
	// long (e.g. a read hung on a frozen NAS) and fails the job as retryable.
	// Default 5m. 0 disables. Minimum 1s.
	StallTimeout Duration `yaml:"stall_timeout" doc:"Abort a job (retryable) when ffmpeg makes no progress for this long, e.g. a frozen NAS; 0 disables."`
	// PreventSleep asks the OS not to suspend the computer while a job runs
	// (Windows SetThreadExecutionState, macOS caffeinate, Linux systemd-inhibit).
	// Default true. Idle workers never keep the computer awake.
	PreventSleep bool `yaml:"prevent_sleep" doc:"Keep the computer from going to sleep while a job runs (never while idle)."`

	// Source is the config file that was loaded ("" if none). Not serialized.
	Source string `yaml:"-"`
}

// Built-in defaults. Directories are per-OS; see DefaultTempDir and DefaultStateDir.
const (
	DefaultSyncInterval   = 5 * time.Second
	DefaultLogLevel       = "info"
	DefaultLogFormat      = "text"
	DefaultFFmpegPath     = "ffmpeg"
	DefaultFFprobePath    = "ffprobe"
	DefaultPriority       = "low"
	DefaultHWAccel        = "auto"
	DefaultX264Preset     = "veryfast"
	DefaultVAAPIDevice    = "/dev/dri/renderD128"
	DefaultBusyCPUPercent = 85
	DefaultBusyRAMPercent = 90
	DefaultMinFreeDiskMB  = 1024
	DefaultStallTimeout   = 5 * time.Minute

	// MinSyncInterval and MaxSyncInterval bound sync_interval.
	MinSyncInterval = time.Second
	MaxSyncInterval = 5 * time.Minute
)

// EnvPrefix is prepended to the upper-cased YAML key to form a field's env var.
const EnvPrefix = "WORKER_"

// EnvConfigPath names the env var holding the config file path.
const EnvConfigPath = "WORKER_CONFIG"

// HWAccelFamilies are the hardware encoder families hwaccel may list.
var HWAccelFamilies = []string{"nvenc", "qsv", "vaapi", "videotoolbox", "amf", "v4l2m2m"}

var (
	logLevels   = []string{"debug", "info", "warn", "error"}
	logFormats  = []string{"text", "json"}
	priorities  = []string{"low", "idle", "normal"}
	x264Presets = []string{"ultrafast", "superfast", "veryfast", "faster", "fast", "medium", "slow", "slower", "veryslow", "placebo"}
)

// LoadOptions controls where configuration comes from.
type LoadOptions struct {
	// Path is an explicit config file (from --config). When empty, $WORKER_CONFIG
	// and then SearchPaths() are tried; a missing file is fine if env vars
	// provide the required settings. An explicit Path that does not exist is an error.
	Path string
	// Getenv defaults to os.Getenv; tests inject their own.
	Getenv func(string) string
}

// ErrNotImplemented is kept for API compatibility; nothing returns it any more.
var ErrNotImplemented = errors.New("not implemented")

// Default returns the built-in defaults (with per-OS dirs filled in).
func Default() Config {
	return Config{
		TempDir:         DefaultTempDir(),
		StateDir:        DefaultStateDir(),
		SyncInterval:    Duration(DefaultSyncInterval),
		LogLevel:        DefaultLogLevel,
		LogFormat:       DefaultLogFormat,
		FFmpegPath:      DefaultFFmpegPath,
		FFprobePath:     DefaultFFprobePath,
		Priority:        DefaultPriority,
		HWAccel:         DefaultHWAccel,
		EncoderFallback: true,
		X264Preset:      DefaultX264Preset,
		VAAPIDevice:     DefaultVAAPIDevice,
		BusyCPUPercent:  DefaultBusyCPUPercent,
		BusyRAMPercent:  DefaultBusyRAMPercent,
		MinFreeDiskMB:   DefaultMinFreeDiskMB,
		StallTimeout:    Duration(DefaultStallTimeout),
		PreventSleep:    true,
	}
}

// Load builds the configuration: Default() < file < env, then Normalize().
func Load(opts LoadOptions) (*Config, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	c := Default()

	path, err := findFile(opts.Path, getenv)
	if err != nil {
		return nil, err
	}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config: %w", err)
		}
		if err := c.applyYAML(path, data); err != nil {
			return nil, err
		}
		c.Source = path
	}
	if err := c.applyEnv(getenv); err != nil {
		return nil, err
	}
	if err := c.Normalize(); err != nil {
		if c.Source != "" {
			return nil, fmt.Errorf("config %s: %w", c.Source, err)
		}
		return nil, fmt.Errorf("config: %w", err)
	}
	return &c, nil
}

// searchPathsFn is swapped by tests so a config file on the developer's
// machine cannot leak into them.
var searchPathsFn = SearchPaths

// findFile picks the config file: explicit path, then $WORKER_CONFIG, then the
// first existing SearchPaths entry. "" means no file (env-only configuration).
func findFile(explicit string, getenv func(string) string) (string, error) {
	for _, p := range []struct{ path, from string }{
		{explicit, "--config"},
		{strings.TrimSpace(getenv(EnvConfigPath)), EnvConfigPath},
	} {
		if p.path == "" {
			continue
		}
		fi, err := os.Stat(p.path)
		if err != nil {
			return "", fmt.Errorf("config file from %s: %w", p.from, err)
		}
		if fi.IsDir() {
			return "", fmt.Errorf("config file from %s: %s is a directory", p.from, p.path)
		}
		return p.path, nil
	}
	for _, p := range searchPathsFn() {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	return "", nil
}

// field describes one configurable struct field.
type field struct {
	index int
	key   string // yaml key
	doc   string
}

// fields lists the configurable fields in declaration order (yaml:"-" excluded).
var fields = func() []field {
	t := reflect.TypeFor[Config]()
	var out []field
	for i := range t.NumField() {
		f := t.Field(i)
		key, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if key == "" || key == "-" {
			continue
		}
		out = append(out, field{index: i, key: key, doc: f.Tag.Get("doc")})
	}
	return out
}()

// Keys returns every config-file key in declaration order.
func Keys() []string {
	keys := make([]string, len(fields))
	for i, f := range fields {
		keys[i] = f.key
	}
	return keys
}

// EnvName returns the environment variable for a config key, e.g.
// "nas_mount_path" -> "WORKER_NAS_MOUNT_PATH".
func EnvName(key string) string { return EnvPrefix + strings.ToUpper(key) }

func fieldByKey(key string) (field, bool) {
	for _, f := range fields {
		if f.key == key {
			return f, true
		}
	}
	return field{}, false
}

// applyYAML decodes a config file on top of c. Keys are checked against the
// known set first so that a typo is an error with a suggestion instead of a
// silently ignored setting.
func (c *Config) applyYAML(path string, data []byte) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var root yaml.Node
	if err := dec.Decode(&root); err != nil {
		if errors.Is(err, io.EOF) {
			return nil // empty file
		}
		msg := oneLine(err.Error())
		if strings.Contains(msg, "escape character") {
			msg += ` (hint: inside double quotes a backslash starts an escape; write Windows paths in single quotes, e.g. 'Z:\media')`
		}
		return fmt.Errorf("config %s: %s", path, msg)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("config %s: only one YAML document is allowed", path)
	}
	doc := &root
	if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
		doc = doc.Content[0]
	}
	if doc.Kind == yaml.ScalarNode && doc.Tag == "!!null" {
		return nil // only comments
	}
	if doc.Kind != yaml.MappingNode {
		return fmt.Errorf("config %s:%d: expected \"key: value\" lines", path, doc.Line)
	}

	var errs []error
	v := reflect.ValueOf(c).Elem()
	seen := make(map[string]int, len(doc.Content)/2)
	for i := 0; i+1 < len(doc.Content); i += 2 {
		k, val := doc.Content[i], doc.Content[i+1]
		if line, dup := seen[k.Value]; dup {
			errs = append(errs, fmt.Errorf("config %s:%d: key %q is already set on line %d", path, k.Line, k.Value, line))
			continue
		}
		seen[k.Value] = k.Line
		f, ok := fieldByKey(k.Value)
		if !ok {
			msg := fmt.Sprintf("config %s:%d: unknown key %q", path, k.Line, k.Value)
			if s := suggest(k.Value, Keys()); s != "" {
				msg += fmt.Sprintf(" (did you mean %q?)", s)
			}
			errs = append(errs, errors.New(msg))
			continue
		}
		if val.Kind == yaml.AliasNode && val.Alias != nil {
			val = val.Alias
		}
		if val.Kind != yaml.ScalarNode {
			errs = append(errs, fmt.Errorf("config %s:%d: %s: must be a single value", path, val.Line, f.key))
			continue
		}
		if val.Tag == "!!null" {
			continue // "key:" with no value keeps the default
		}
		if err := setFromString(v.Field(f.index), val.Value); err != nil {
			errs = append(errs, fmt.Errorf("config %s:%d: %s: %w", path, val.Line, f.key, err))
		}
	}
	return errors.Join(errs...)
}

// applyEnv overrides fields from WORKER_<KEY> variables. Empty values are ignored.
func (c *Config) applyEnv(getenv func(string) string) error {
	var errs []error
	v := reflect.ValueOf(c).Elem()
	for _, f := range fields {
		name := EnvName(f.key)
		s := strings.TrimSpace(getenv(name))
		if s == "" {
			continue
		}
		if err := setFromString(v.Field(f.index), s); err != nil {
			errs = append(errs, fmt.Errorf("env %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

var durationType = reflect.TypeFor[Duration]()

// setFromString parses s into the field according to its type. It is shared
// by the YAML and env paths so both accept exactly the same syntax.
func setFromString(fv reflect.Value, s string) error {
	if fv.Type() == durationType {
		d, err := ParseDuration(s)
		if err != nil {
			return err
		}
		fv.SetInt(int64(d))
		return nil
	}
	switch fv.Kind() {
	case reflect.String:
		fv.SetString(s)
	case reflect.Bool:
		b, err := parseBool(s)
		if err != nil {
			return err
		}
		fv.SetBool(b)
	case reflect.Int, reflect.Int64:
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil || fv.OverflowInt(n) {
			return fmt.Errorf("invalid integer %q", s)
		}
		fv.SetInt(n)
	case reflect.Uint, reflect.Uint64:
		n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
		if err != nil || fv.OverflowUint(n) {
			return fmt.Errorf("invalid non-negative integer %q", s)
		}
		fv.SetUint(n)
	case reflect.Float64:
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("invalid number %q", s)
		}
		fv.SetFloat(f)
	default:
		return fmt.Errorf("unsupported field type %s", fv.Type()) // programming error
	}
	return nil
}

func parseBool(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1", "yes", "y", "on":
		return true, nil
	case "false", "0", "no", "n", "off":
		return false, nil
	}
	return false, fmt.Errorf("invalid boolean %q (use true or false)", s)
}

// Normalize fills derived values (WorkerID from hostname, cleaned paths,
// lower-cased enums) and validates. Call it again after applying CLI flag overrides.
//
// It has no filesystem side effects: directories are not created and the NAS
// path is not required to exist yet (the NAS may still be booting; the worker
// checks reachability continuously). Relative temp_dir/state_dir are resolved
// against the current directory. All problems are reported at once, each
// prefixed with its key.
func (c *Config) Normalize() error {
	var errs []error
	bad := func(key, format string, args ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", key, fmt.Sprintf(format, args...)))
	}
	trim := func(p *string) { *p = strings.TrimSpace(*p) }
	for _, p := range []*string{&c.OrchestratorURL, &c.WorkerID, &c.AuthToken, &c.NASMountPath,
		&c.TempDir, &c.StateDir, &c.LogLevel, &c.LogFormat, &c.FFmpegPath, &c.FFprobePath,
		&c.Priority, &c.HWAccel, &c.X264Preset, &c.VAAPIDevice} {
		trim(p)
	}

	// worker_id
	if c.WorkerID == "" {
		h, err := os.Hostname()
		h = strings.TrimSpace(h)
		if err != nil || h == "" {
			bad("worker_id", "not set and the hostname is unavailable (%v); set worker_id", err)
		}
		c.WorkerID = h
	}
	if c.WorkerID != "" {
		if len(c.WorkerID) > 255 || hasControl(c.WorkerID) {
			bad("worker_id", "must be at most 255 printable characters")
		}
	}

	// orchestrator_url
	if u, err := NormalizeOrchestratorURL(c.OrchestratorURL); err != nil {
		bad("orchestrator_url", "%v", err)
	} else {
		c.OrchestratorURL = u
	}

	if hasControl(c.AuthToken) {
		bad("auth_token", "must not contain control characters or line breaks")
	}

	// nas_mount_path
	switch {
	case c.NASMountPath == "":
		bad("nas_mount_path", "required: the directory where the NAS share is mounted on this computer (e.g. /mnt/nas)")
	case !filepath.IsAbs(c.NASMountPath):
		hint := ""
		if len(c.NASMountPath) == 2 && c.NASMountPath[1] == ':' {
			hint = " (use '" + c.NASMountPath + `\')`
		}
		bad("nas_mount_path", "must be an absolute path, got %q%s", c.NASMountPath, hint)
	default:
		c.NASMountPath = filepath.Clean(c.NASMountPath)
	}

	// directories
	for _, d := range []struct {
		key string
		p   *string
		def func() string
	}{{"temp_dir", &c.TempDir, DefaultTempDir}, {"state_dir", &c.StateDir, DefaultStateDir}} {
		if *d.p == "" {
			*d.p = d.def()
		}
		abs, err := filepath.Abs(*d.p)
		if err != nil {
			bad(d.key, "%v", err)
			continue
		}
		*d.p = abs
	}

	// sync_interval: 0 means default.
	if c.SyncInterval == 0 {
		c.SyncInterval = Duration(DefaultSyncInterval)
	}
	if d := c.SyncInterval.Std(); d < MinSyncInterval || d > MaxSyncInterval {
		bad("sync_interval", "must be between %s and %s, got %s", Duration(MinSyncInterval), Duration(MaxSyncInterval), c.SyncInterval)
	}

	// enums
	enum := func(key string, p *string, def string, allowed []string, aliases map[string]string) {
		*p = strings.ToLower(*p)
		if *p == "" {
			*p = def
		}
		if a, ok := aliases[*p]; ok {
			*p = a
		}
		if !contains(allowed, *p) {
			msg := fmt.Sprintf("must be one of %s, got %q", strings.Join(allowed, ", "), *p)
			if s := suggest(*p, allowed); s != "" {
				msg += fmt.Sprintf(" (did you mean %q?)", s)
			}
			bad(key, "%s", msg)
		}
	}
	enum("log_level", &c.LogLevel, DefaultLogLevel, logLevels, map[string]string{"warning": "warn"})
	enum("log_format", &c.LogFormat, DefaultLogFormat, logFormats, nil)
	enum("priority", &c.Priority, DefaultPriority, priorities, nil)
	enum("x264_preset", &c.X264Preset, DefaultX264Preset, x264Presets, nil)
	if h, err := normalizeHWAccel(c.HWAccel); err != nil {
		bad("hwaccel", "%v", err)
	} else {
		c.HWAccel = h
	}

	if c.FFmpegPath == "" {
		c.FFmpegPath = DefaultFFmpegPath
	}
	if c.FFprobePath == "" {
		c.FFprobePath = DefaultFFprobePath
	}
	if c.VAAPIDevice == "" {
		c.VAAPIDevice = DefaultVAAPIDevice
	}

	if c.MaxThreads < 0 || c.MaxThreads > 1024 {
		bad("max_threads", "must be between 0 (automatic) and 1024, got %d", c.MaxThreads)
	}
	for _, p := range []struct {
		key string
		v   float64
	}{{"busy_cpu_percent", c.BusyCPUPercent}, {"busy_ram_percent", c.BusyRAMPercent}} {
		if math.IsNaN(p.v) || p.v < 0 || p.v > 100 {
			bad(p.key, "must be between 0 (disabled) and 100, got %v", p.v)
		}
	}
	if d := c.StallTimeout.Std(); d < 0 || (d > 0 && d < time.Second) {
		bad("stall_timeout", "must be 0 (disabled) or at least 1s, got %s", c.StallTimeout)
	}
	return errors.Join(errs...)
}

// NormalizeOrchestratorURL validates an orchestrator address: "auto" or an
// http(s) URL with a host. The scheme and host are lower-cased and a trailing
// slash is removed. Exported for the CLI's --orchestrator flag.
func NormalizeOrchestratorURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New(`required: the orchestrator address, e.g. "http://192.168.1.10:8080", or "auto"`)
	}
	if strings.EqualFold(s, "auto") {
		return "auto", nil
	}
	if !strings.Contains(s, "://") {
		return "", fmt.Errorf("%q has no scheme (did you mean %q?)", s, "http://"+s)
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid URL %q: %w", s, err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("scheme must be http or https, got %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("%q has no host", s)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%q must not contain credentials, a query or a fragment (use auth_token for secrets)", s)
	}
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/"), nil
}

// normalizeHWAccel validates and canonicalizes the hwaccel setting.
func normalizeHWAccel(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || s == "auto" || s == "none" {
		if s == "" {
			s = DefaultHWAccel
		}
		return s, nil
	}
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if part == "auto" || part == "none" {
			return "", fmt.Errorf("%q cannot be combined with other values", part)
		}
		if !contains(HWAccelFamilies, part) {
			msg := fmt.Sprintf("unknown hardware family %q: use auto, none, or a comma-separated list of %s", part, strings.Join(HWAccelFamilies, ", "))
			if sg := suggest(part, HWAccelFamilies); sg != "" {
				msg += fmt.Sprintf(" (did you mean %q?)", sg)
			}
			return "", errors.New(msg)
		}
		if !contains(out, part) {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return DefaultHWAccel, nil
	}
	return strings.Join(out, ","), nil
}

// HWAccelAllowed reports whether the hwaccel setting permits a hardware
// encoder family ("nvenc", "qsv", ...). "auto" allows all, "none" none.
func (c *Config) HWAccelAllowed(family string) bool {
	switch c.HWAccel {
	case "", "auto":
		return true
	case "none":
		return false
	}
	family = strings.ToLower(family)
	for f := range strings.SplitSeq(c.HWAccel, ",") {
		if f == family {
			return true
		}
	}
	return false
}

// Redacted returns a copy safe to log (AuthToken masked).
func (c Config) Redacted() Config {
	if c.AuthToken != "" {
		c.AuthToken = "***"
	}
	return c
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func hasControl(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// suggest returns the candidate closest to s, or "" if none is close enough.
// Hyphens/case are normalized first so "NAS-Mount-Path" finds "nas_mount_path".
func suggest(s string, candidates []string) string {
	norm := strings.ToLower(strings.ReplaceAll(s, "-", "_"))
	best, bestDist := "", math.MaxInt
	for _, c := range candidates {
		if d := levenshtein(norm, c); d < bestDist {
			best, bestDist = c, d
		}
	}
	if bestDist <= max(2, len(norm)/3) {
		return best
	}
	return ""
}

// levenshtein is the classic edit distance (two-row DP). Inputs are short keys.
func levenshtein(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
