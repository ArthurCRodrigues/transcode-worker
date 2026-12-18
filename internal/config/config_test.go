package config

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// env is a fake environment for LoadOptions.Getenv.
type env map[string]string

func (e env) get(k string) string { return e[k] }

// noSearch keeps config files on the developer's machine out of the test.
func noSearch(t *testing.T) {
	t.Helper()
	old := searchPathsFn
	searchPathsFn = func() []string { return nil }
	t.Cleanup(func() { searchPathsFn = old })
}

func absPath(t *testing.T, p string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return `C:\` + strings.ReplaceAll(strings.TrimPrefix(p, "/"), "/", `\`)
	}
	return p
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadEnvOnlyAppliesDefaults(t *testing.T) {
	noSearch(t)
	nas := absPath(t, "/mnt/nas")
	c, err := Load(LoadOptions{Getenv: env{
		"WORKER_ORCHESTRATOR_URL": "http://192.168.1.10:8080/",
		"WORKER_NAS_MOUNT_PATH":   nas,
	}.get})
	if err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	want := Default()
	want.OrchestratorURL = "http://192.168.1.10:8080"
	want.NASMountPath = nas
	want.WorkerID = strings.TrimSpace(host)
	if !reflect.DeepEqual(*c, want) {
		t.Fatalf("got  %+v\nwant %+v", *c, want)
	}
	if c.SyncInterval.Std() != 5*time.Second || !c.EncoderFallback || c.Source != "" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

// The config file format of the original worker must keep working.
func TestLoadLegacyConfigFile(t *testing.T) {
	noSearch(t)
	p := writeFile(t, `# config.yml

# [REQUIRED] The base URL of the Udoo Quad control plane
orchestrator_url: "http://192.168.1.100:8080"

# [OPTIONAL] Unique identifier for this worker.
worker_id: ""

nas_mount_path: "/mnt/nas"
temp_dir: "/tmp/transcode-worker"
sync_interval: 10s
log_level: "info"
`)
	if runtime.GOOS == "windows" {
		t.Skip("legacy file uses Unix paths")
	}
	c, err := Load(LoadOptions{Path: p, Getenv: env{}.get})
	if err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	if c.OrchestratorURL != "http://192.168.1.100:8080" || c.NASMountPath != "/mnt/nas" ||
		c.TempDir != "/tmp/transcode-worker" || c.SyncInterval.Std() != 10*time.Second ||
		c.WorkerID != strings.TrimSpace(host) || c.LogLevel != "info" || c.Source != p {
		t.Fatalf("unexpected config: %+v", c)
	}
}

func TestLoadUnknownKeySuggestsFix(t *testing.T) {
	noSearch(t)
	p := writeFile(t, "orchestrator_url: auto\nnas_mount_paht: /mnt/nas\nLog-Level: debug\nbogus_thing: 1\n")
	_, err := Load(LoadOptions{Path: p, Getenv: env{}.get})
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	for _, want := range []string{
		`:2: unknown key "nas_mount_paht" (did you mean "nas_mount_path"?)`,
		`:3: unknown key "Log-Level" (did you mean "log_level"?)`,
		`:4: unknown key "bogus_thing"`,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
	if strings.Contains(msg, `"bogus_thing" (did you mean`) {
		t.Errorf("nonsense key should get no suggestion: %q", msg)
	}
}

func TestLoadFileErrors(t *testing.T) {
	noSearch(t)
	cases := map[string]string{
		"type error":     "orchestrator_url: auto\nnas_mount_path: /mnt/nas\nmax_threads: lots\n",
		"bad bool":       "orchestrator_url: auto\nnas_mount_path: /mnt/nas\nencoder_fallback: maybe\n",
		"bad duration":   "orchestrator_url: auto\nnas_mount_path: /mnt/nas\nsync_interval: soon\n",
		"not a mapping":  "- a\n- b\n",
		"nested value":   "orchestrator_url: auto\nnas_mount_path: {a: 1}\n",
		"two documents":  "orchestrator_url: auto\n---\nnas_mount_path: /mnt/nas\n",
		"syntax":         "orchestrator_url: [\n",
		"bad escape":     "orchestrator_url: auto\nnas_mount_path: \"Z:\\media\"\n",
		"duplicate keys": "orchestrator_url: auto\norchestrator_url: auto\nnas_mount_path: /mnt/nas\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(LoadOptions{Path: writeFile(t, content), Getenv: env{}.get})
			if err == nil {
				t.Fatal("expected error")
			}
			t.Log(err)
		})
	}
	_, err := Load(LoadOptions{Path: writeFile(t, "nas_mount_path: \"Z:\\media\"\n"), Getenv: env{}.get})
	if err == nil || !strings.Contains(err.Error(), "single quotes") {
		t.Fatalf("want a hint about single quotes, got %v", err)
	}
	_, err = Load(LoadOptions{Path: writeFile(t, "orchestrator_url: auto\nnas_mount_path: /x\nmax_threads: lots\n"), Getenv: env{}.get})
	if err == nil || !strings.Contains(err.Error(), ":3: max_threads:") {
		t.Fatalf("error should name the line and key, got %v", err)
	}
}

func TestLoadEmptyFileAndNullValues(t *testing.T) {
	noSearch(t)
	e := env{"WORKER_ORCHESTRATOR_URL": "auto", "WORKER_NAS_MOUNT_PATH": absPath(t, "/mnt/nas")}
	for _, content := range []string{"", "# only a comment\n", "log_level:\nsync_interval:\n"} {
		c, err := Load(LoadOptions{Path: writeFile(t, content), Getenv: e.get})
		if err != nil {
			t.Fatalf("%q: %v", content, err)
		}
		if c.LogLevel != "info" || c.SyncInterval.Std() != DefaultSyncInterval {
			t.Fatalf("%q: defaults not kept: %+v", content, c)
		}
	}
}

func TestEnvOverridesFile(t *testing.T) {
	noSearch(t)
	p := writeFile(t, "orchestrator_url: http://a:1\nnas_mount_path: /mnt/a\nsync_interval: 10\nlog_level: debug\nencoder_fallback: true\n")
	nas := absPath(t, "/mnt/b")
	c, err := Load(LoadOptions{Path: p, Getenv: env{
		"WORKER_ORCHESTRATOR_URL":   "HTTP://B:2/",
		"WORKER_NAS_MOUNT_PATH":     nas,
		"WORKER_SYNC_INTERVAL":      "7",
		"WORKER_ENCODER_FALLBACK":   "no",
		"WORKER_BUSY_CPU_PERCENT":   "50.5",
		"WORKER_MIN_FREE_DISK_MB":   "2048",
		"WORKER_HWACCEL":            " NVENC , qsv,nvenc ",
		"WORKER_STALL_TIMEOUT":      "2m",
		"WORKER_LOG_LEVEL":          "", // empty env = unset
		"WORKER_AUTH_TOKEN":         "s3cret",
		"WORKER_UNRELATED_VARIABLE": "x",
	}.get})
	if err != nil {
		t.Fatal(err)
	}
	if c.OrchestratorURL != "http://b:2" || c.NASMountPath != nas || c.SyncInterval.Std() != 7*time.Second ||
		c.EncoderFallback || c.BusyCPUPercent != 50.5 || c.MinFreeDiskMB != 2048 || c.HWAccel != "nvenc,qsv" ||
		c.StallTimeout.Std() != 2*time.Minute || c.LogLevel != "debug" || c.AuthToken != "s3cret" {
		t.Fatalf("unexpected config: %+v", c)
	}
}

func TestEnvErrorsNameTheVariable(t *testing.T) {
	noSearch(t)
	for k, v := range map[string]string{
		"WORKER_MAX_THREADS":      "four",
		"WORKER_ENCODER_FALLBACK": "perhaps",
		"WORKER_SYNC_INTERVAL":    "fast",
		"WORKER_MIN_FREE_DISK_MB": "-1",
		"WORKER_BUSY_RAM_PERCENT": "NaN",
	} {
		e := env{"WORKER_ORCHESTRATOR_URL": "auto", "WORKER_NAS_MOUNT_PATH": absPath(t, "/mnt/nas"), k: v}
		_, err := Load(LoadOptions{Getenv: e.get})
		if err == nil || !strings.Contains(err.Error(), k) {
			t.Errorf("%s=%s: want error naming the variable, got %v", k, v, err)
		}
	}
}

// Every field must be settable from the environment (the mapping is derived
// by reflection, so this also guards new fields with unsupported types).
func TestEveryFieldHasAnEnvVar(t *testing.T) {
	noSearch(t)
	sample := map[reflect.Kind]string{
		reflect.String: "", reflect.Bool: "false", reflect.Int: "3",
		reflect.Uint64: "7", reflect.Float64: "42", reflect.Int64: "9s",
	}
	e := env{}
	for _, f := range fields {
		kind := reflect.TypeFor[Config]().Field(f.index).Type.Kind()
		v, ok := sample[kind]
		if !ok {
			t.Fatalf("field %s has unsupported kind %s", f.key, kind)
		}
		if kind == reflect.String {
			v = "x"
		}
		e[EnvName(f.key)] = v
	}
	c := Default()
	if err := c.applyEnv(e.get); err != nil {
		t.Fatal(err)
	}
	v := reflect.ValueOf(c)
	for _, f := range fields {
		fv := v.Field(f.index)
		if fv.Kind() == reflect.Bool {
			// Bools default to true where they exist; the sample flips them off.
			if fv.Bool() {
				t.Errorf("%s was not set from %s", f.key, EnvName(f.key))
			}
			continue
		}
		if fv.IsZero() {
			t.Errorf("%s was not set from %s", f.key, EnvName(f.key))
		}
	}
	if c.EncoderFallback {
		t.Error("encoder_fallback not set from env")
	}
	if got := EnvName("nas_mount_path"); got != "WORKER_NAS_MOUNT_PATH" {
		t.Fatal(got)
	}
}

func TestConfigFileLookup(t *testing.T) {
	noSearch(t)
	e := env{"WORKER_ORCHESTRATOR_URL": "auto", "WORKER_NAS_MOUNT_PATH": absPath(t, "/mnt/nas")}

	if _, err := Load(LoadOptions{Path: filepath.Join(t.TempDir(), "missing.yml"), Getenv: e.get}); err == nil {
		t.Fatal("explicit missing path must be an error")
	}
	if _, err := Load(LoadOptions{Path: t.TempDir(), Getenv: e.get}); err == nil {
		t.Fatal("a directory is not a config file")
	}

	p := writeFile(t, "log_level: warn\n")
	e2 := env{"WORKER_CONFIG": p, "WORKER_ORCHESTRATOR_URL": "auto", "WORKER_NAS_MOUNT_PATH": absPath(t, "/mnt/nas")}
	c, err := Load(LoadOptions{Getenv: e2.get})
	if err != nil || c.Source != p || c.LogLevel != "warn" {
		t.Fatalf("WORKER_CONFIG not used: %+v %v", c, err)
	}
	e2["WORKER_CONFIG"] = filepath.Join(t.TempDir(), "nope.yml")
	if _, err := Load(LoadOptions{Getenv: e2.get}); err == nil || !strings.Contains(err.Error(), "WORKER_CONFIG") {
		t.Fatalf("missing WORKER_CONFIG file must be an error naming it, got %v", err)
	}

	// Search paths: first existing file wins.
	dir := t.TempDir()
	first, second := filepath.Join(dir, "a.yml"), filepath.Join(dir, "b.yml")
	os.WriteFile(second, []byte("log_level: error\n"), 0o600)
	searchPathsFn = func() []string { return []string{first, second} }
	c, err = Load(LoadOptions{Getenv: e.get})
	if err != nil || c.Source != second || c.LogLevel != "error" {
		t.Fatalf("search path not used: %+v %v", c, err)
	}
	// No file at all is fine when env provides the required settings.
	searchPathsFn = func() []string { return []string{first} }
	if c, err = Load(LoadOptions{Getenv: e.get}); err != nil || c.Source != "" {
		t.Fatalf("env-only config failed: %v", err)
	}
	// ...but not when it does not.
	if _, err = Load(LoadOptions{Getenv: env{}.get}); err == nil ||
		!strings.Contains(err.Error(), "orchestrator_url") || !strings.Contains(err.Error(), "nas_mount_path") {
		t.Fatalf("want both required keys reported, got %v", err)
	}
}

func valid(t *testing.T) Config {
	c := Default()
	c.OrchestratorURL = "http://nas:8080"
	c.NASMountPath = absPath(t, "/mnt/nas")
	c.WorkerID = "pc"
	return c
}

func TestNormalizeValidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		key    string // expected key in the error; "" = valid
	}{
		{"ok", func(c *Config) {}, ""},
		{"auto url", func(c *Config) { c.OrchestratorURL = "AUTO" }, ""},
		{"https with path", func(c *Config) { c.OrchestratorURL = "https://nas.local/orch/" }, ""},
		{"no scheme", func(c *Config) { c.OrchestratorURL = "192.168.1.10:8080" }, "orchestrator_url"},
		{"ftp", func(c *Config) { c.OrchestratorURL = "ftp://nas" }, "orchestrator_url"},
		{"no host", func(c *Config) { c.OrchestratorURL = "http://" }, "orchestrator_url"},
		{"query", func(c *Config) { c.OrchestratorURL = "http://nas/?x=1" }, "orchestrator_url"},
		{"relative nas", func(c *Config) { c.NASMountPath = "nas" }, "nas_mount_path"},
		{"drive without slash", func(c *Config) { c.NASMountPath = "Z:" }, "nas_mount_path"},
		{"missing nas", func(c *Config) { c.NASMountPath = "" }, "nas_mount_path"},
		{"sync too short", func(c *Config) { c.SyncInterval = Duration(500 * time.Millisecond) }, "sync_interval"},
		{"sync too long", func(c *Config) { c.SyncInterval = Duration(time.Hour) }, "sync_interval"},
		{"log level", func(c *Config) { c.LogLevel = "verbose" }, "log_level"},
		{"log level alias", func(c *Config) { c.LogLevel = "WARNING" }, ""},
		{"log format", func(c *Config) { c.LogFormat = "xml" }, "log_format"},
		{"priority", func(c *Config) { c.Priority = "high" }, "priority"},
		{"hwaccel none", func(c *Config) { c.HWAccel = "None" }, ""},
		{"hwaccel typo", func(c *Config) { c.HWAccel = "nvenc,vapi" }, "hwaccel"},
		{"hwaccel mixed auto", func(c *Config) { c.HWAccel = "auto,nvenc" }, "hwaccel"},
		{"preset", func(c *Config) { c.X264Preset = "turbo" }, "x264_preset"},
		{"cpu percent", func(c *Config) { c.BusyCPUPercent = 101 }, "busy_cpu_percent"},
		{"ram percent", func(c *Config) { c.BusyRAMPercent = -1 }, "busy_ram_percent"},
		{"threads", func(c *Config) { c.MaxThreads = -2 }, "max_threads"},
		{"stall tiny", func(c *Config) { c.StallTimeout = Duration(time.Millisecond) }, "stall_timeout"},
		{"stall negative", func(c *Config) { c.StallTimeout = Duration(-time.Second) }, "stall_timeout"},
		{"stall disabled", func(c *Config) { c.StallTimeout = 0 }, ""},
		{"worker id newline", func(c *Config) { c.WorkerID = "pc\nX-Evil: 1" }, "worker_id"},
		{"token newline", func(c *Config) { c.AuthToken = "a\r\nb" }, "auth_token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := valid(t)
			tc.mutate(&c)
			err := c.Normalize()
			if tc.key == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), tc.key+":") {
				t.Fatalf("want error for %s, got %v", tc.key, err)
			}
			t.Log(err)
		})
	}
}

func TestNormalizeCanonicalizes(t *testing.T) {
	c := valid(t)
	c.OrchestratorURL = " HTTP://NAS.Local:8080/ "
	c.LogLevel, c.LogFormat, c.Priority, c.X264Preset, c.HWAccel = "DEBUG", "JSON", "Idle", "Fast", ""
	c.WorkerID = ""
	c.TempDir, c.StateDir, c.FFmpegPath, c.VAAPIDevice = "", "", "", ""
	c.SyncInterval = 0
	c.NASMountPath = absPath(t, "/mnt//nas/") + string(filepath.Separator)
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	if c.OrchestratorURL != "http://nas.local:8080" || c.LogLevel != "debug" || c.LogFormat != "json" ||
		c.Priority != "idle" || c.X264Preset != "fast" || c.HWAccel != "auto" ||
		c.WorkerID != strings.TrimSpace(host) || c.TempDir != DefaultTempDir() || c.StateDir != DefaultStateDir() ||
		c.FFmpegPath != "ffmpeg" || c.VAAPIDevice != DefaultVAAPIDevice || c.SyncInterval.Std() != DefaultSyncInterval ||
		c.NASMountPath != absPath(t, "/mnt/nas") {
		t.Fatalf("not canonical: %+v", c)
	}
	// Relative directories are made absolute; nothing is created on disk.
	c.TempDir = "scratch-that-does-not-exist"
	if err := c.Normalize(); err != nil || !filepath.IsAbs(c.TempDir) {
		t.Fatalf("temp_dir %q %v", c.TempDir, err)
	}
	if _, err := os.Stat(c.TempDir); !os.IsNotExist(err) {
		t.Fatal("Normalize must not create directories")
	}
	// A second Normalize is a no-op.
	before := c
	if err := c.Normalize(); err != nil || !reflect.DeepEqual(before, c) {
		t.Fatal("Normalize is not idempotent")
	}
}

func TestHWAccelAllowed(t *testing.T) {
	c := valid(t)
	for _, tc := range []struct {
		setting, family string
		want            bool
	}{{"auto", "nvenc", true}, {"none", "nvenc", false}, {"nvenc,qsv", "qsv", true}, {"nvenc,qsv", "vaapi", false}} {
		c.HWAccel = tc.setting
		if got := c.HWAccelAllowed(tc.family); got != tc.want {
			t.Errorf("%s/%s = %v", tc.setting, tc.family, got)
		}
	}
}

func TestRedacted(t *testing.T) {
	c := valid(t)
	if c.Redacted().AuthToken != "" {
		t.Fatal("empty token must stay empty")
	}
	c.AuthToken = "secret"
	if r := c.Redacted(); r.AuthToken != "***" || c.AuthToken != "secret" {
		t.Fatal("Redacted must mask a copy")
	}
}

func TestWriteLoadRoundTrip(t *testing.T) {
	noSearch(t)
	c := valid(t)
	c.AuthToken = `it's "quoted" \ back`
	c.WorkerID = "living-room-pc"
	c.SyncInterval = Duration(1500 * time.Millisecond)
	c.StallTimeout = Duration(90 * time.Minute)
	c.BusyCPUPercent = 72.25
	c.HWAccel = "vaapi,v4l2m2m"
	c.EncoderFallback = false
	c.MaxThreads = 6
	c.MinFreeDiskMB = 1 << 40
	c.TempDir = absPath(t, "/srv/scratch")
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}

	for _, variant := range []func(*Config){
		func(*Config) {},
		func(c *Config) { // automatic defaults are written empty and come back
			c.WorkerID, c.TempDir, c.StateDir = "", "", ""
			c.Normalize()
		},
	} {
		in := c
		variant(&in)
		p := filepath.Join(t.TempDir(), "sub", "dir", "config.yml")
		if err := in.Write(p); err != nil {
			t.Fatal(err)
		}
		out, err := Load(LoadOptions{Path: p, Getenv: env{}.get})
		if err != nil {
			b, _ := os.ReadFile(p)
			t.Fatalf("%v\n%s", err, b)
		}
		out.Source = ""
		if !reflect.DeepEqual(*out, in) {
			b, _ := os.ReadFile(p)
			t.Fatalf("round trip mismatch\n got  %+v\n want %+v\n%s", *out, in, b)
		}
		if runtime.GOOS != "windows" {
			fi, _ := os.Stat(p)
			if fi.Mode().Perm() != 0o600 {
				t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
			}
		}
		b, _ := os.ReadFile(p)
		for _, k := range Keys() {
			if !strings.Contains(string(b), "\n"+k+": ") {
				t.Errorf("key %s missing from written file", k)
			}
		}
		if strings.Count(string(b), "\n# ") < len(Keys()) {
			t.Error("every key needs a comment")
		}
	}
}

func TestWrittenDefaultsArePortable(t *testing.T) {
	c := valid(t)
	host, _ := os.Hostname()
	c.WorkerID = strings.TrimSpace(host)
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	s := string(c.render())
	for _, want := range []string{"\nworker_id: ''\n", "\ntemp_dir: ''\n", "\nstate_dir: ''\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("rendered file lacks %q:\n%s", want, s)
		}
	}
}

func TestQuoteYAML(t *testing.T) {
	for _, s := range []string{"", "plain", `\\nas\media`, `Z:\`, "it's", "yes", "123", "a: b # c", "tab\there", "new\nline", "\u00a0nbsp", "ünïcødé"} {
		var got string
		if err := yaml.Unmarshal([]byte("v: "+quoteYAML(s)), &struct{ V *string }{&got}); err != nil {
			t.Fatalf("%q -> %s: %v", s, quoteYAML(s), err)
		}
		if got != s {
			t.Errorf("%q -> %s -> %q", s, quoteYAML(s), got)
		}
	}
	if quoteYAML(`C:\media`) != `'C:\media'` {
		t.Error("Windows paths should be single-quoted verbatim")
	}
}

func TestDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"10s": 10 * time.Second, "1m30s": 90 * time.Second, "10": 10 * time.Second,
		"1.5": 1500 * time.Millisecond, " 2 ": 2 * time.Second, "": 0, "0": 0, //nolint:gocritic // the whitespace is what is being tested
	} {
		d, err := ParseDuration(in)
		if err != nil || d.Std() != want {
			t.Errorf("%q: got %v %v, want %v", in, d, err, want)
		}
	}
	for _, in := range []string{"ten", "10 s", "1e300", "NaN", "Inf"} {
		if _, err := ParseDuration(in); err == nil {
			t.Errorf("%q: expected error", in)
		}
	}
	for d, want := range map[time.Duration]string{5 * time.Second: "5s", 5 * time.Minute: "5m", 90 * time.Minute: "1h30m", time.Hour: "1h", 0: "0s", 1500 * time.Millisecond: "1.5s"} {
		if got := Duration(d).String(); got != want {
			t.Errorf("%v: got %q want %q", d, got, want)
		}
	}
	var s struct{ D Duration }
	if err := yaml.Unmarshal([]byte("d: 12"), &s); err != nil || s.D.Std() != 12*time.Second {
		t.Fatalf("yaml: %v %v", s.D, err)
	}
	var d Duration
	if err := d.Set("3m"); err != nil || d.Std() != 3*time.Minute {
		t.Fatal("flag.Value Set failed")
	}
}

func TestSuggest(t *testing.T) {
	for in, want := range map[string]string{
		"nas_mount_paht": "nas_mount_path", "orchestrator-url": "orchestrator_url",
		"SYNC_INTERVAL": "sync_interval", "workerid": "worker_id", "zzzzzz": "",
	} {
		if got := suggest(in, Keys()); got != want {
			t.Errorf("suggest(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPlatformPaths(t *testing.T) {
	j := filepath.Join
	e := env{}
	linuxUser := platform{goos: "linux", getenv: e.get, home: "/home/ana", cwd: "/work"}
	if got, want := linuxUser.searchPaths(), []string{
		j("/work", "config.yml"), j("/home/ana/.config/transcode-worker", "config.yml"), j("/etc/transcode-worker", "config.yml"),
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("linux search: %v", got)
	}
	if got := linuxUser.defaultPath(); got != j("/home/ana/.config/transcode-worker", "config.yml") {
		t.Errorf("linux user default path: %s", got)
	}
	if got := linuxUser.defaultStateDir(); got != j("/home/ana/.local/state/transcode-worker") {
		t.Errorf("linux user state: %s", got)
	}
	if runtime.GOOS != "windows" { // "/cfg" is not absolute on Windows
		xdg := linuxUser
		xdg.getenv = env{"XDG_CONFIG_HOME": "/cfg", "XDG_STATE_HOME": "/st"}.get
		if got := xdg.searchPaths()[1]; got != j("/cfg/transcode-worker", "config.yml") {
			t.Errorf("xdg search: %s", got)
		}
		if got := xdg.defaultStateDir(); got != j("/st/transcode-worker") {
			t.Errorf("xdg state: %s", got)
		}
		xdg.getenv = env{"XDG_CONFIG_HOME": "relative/dir"}.get // ignored per the XDG spec
		if got := xdg.searchPaths()[1]; got != j("/home/ana/.config/transcode-worker", "config.yml") {
			t.Errorf("relative XDG_CONFIG_HOME must be ignored: %s", got)
		}
	}
	linuxRoot := platform{goos: "linux", getenv: e.get, home: "/root", root: true, cwd: "/"}
	if got := linuxRoot.defaultPath(); got != j("/etc/transcode-worker", "config.yml") {
		t.Errorf("linux root default: %s", got)
	}
	if got := linuxRoot.defaultStateDir(); got != j("/var/lib/transcode-worker") {
		t.Errorf("linux root state: %s", got)
	}
	noHome := platform{goos: "linux", getenv: e.get}
	if got := noHome.defaultStateDir(); got != j("/var/lib/transcode-worker") {
		t.Errorf("no-home state: %s", got)
	}
	if got := noHome.searchPaths(); got[0] != "config.yml" {
		t.Errorf("no-cwd search: %v", got)
	}

	bsdRoot := platform{goos: "freebsd", getenv: e.get, root: true, cwd: "/"}
	if got := bsdRoot.defaultPath(); got != j("/usr/local/etc/transcode-worker", "config.yml") {
		t.Errorf("bsd default: %s", got)
	}
	if got := bsdRoot.defaultStateDir(); got != j("/var/db/transcode-worker") {
		t.Errorf("bsd state: %s", got)
	}

	mac := platform{goos: "darwin", getenv: e.get, home: "/Users/ana", cwd: "/Users/ana"}
	as := j("/Users/ana/Library/Application Support/transcode-worker")
	if got, want := mac.searchPaths(), []string{
		j("/Users/ana", "config.yml"), j(as, "config.yml"), j("/usr/local/etc/transcode-worker", "config.yml"), j("/etc/transcode-worker", "config.yml"),
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("mac search: %v", got)
	}
	if mac.defaultPath() != j(as, "config.yml") || mac.defaultStateDir() != as {
		t.Errorf("mac user: %s %s", mac.defaultPath(), mac.defaultStateDir())
	}
	mac.root = true
	if mac.defaultPath() != j("/usr/local/etc/transcode-worker", "config.yml") ||
		mac.defaultStateDir() != j("/Library/Application Support/transcode-worker") {
		t.Errorf("mac root: %s %s", mac.defaultPath(), mac.defaultStateDir())
	}

	win := platform{goos: "windows", getenv: env{"ProgramData": "D:/PD"}.get, exeDir: "C:/Tools/tw", cwd: "C:/Windows/System32"}
	if got, want := win.searchPaths(), []string{
		j("C:/Windows/System32", "config.yml"), j("C:/Tools/tw", "config.yml"), j("D:/PD/transcode-worker", "config.yml"),
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("windows search: %v", got)
	}
	if win.defaultPath() != j("D:/PD/transcode-worker", "config.yml") || win.defaultStateDir() != j("D:/PD/transcode-worker") {
		t.Errorf("windows: %s %s", win.defaultPath(), win.defaultStateDir())
	}
	win.cwd = win.exeDir // duplicates are removed
	if got := win.searchPaths(); len(got) != 2 {
		t.Errorf("windows dedupe: %v", got)
	}
	win.getenv = env{}.get
	if got := win.defaultStateDir(); got != j(`C:\ProgramData`, "transcode-worker") {
		t.Errorf("windows fallback: %s", got)
	}

	// The real functions must at least produce absolute-looking, non-empty paths.
	if len(SearchPaths()) == 0 || DefaultPath() == "" || DefaultStateDir() == "" || !filepath.IsAbs(DefaultTempDir()) {
		t.Error("real path helpers returned nothing useful")
	}
}
