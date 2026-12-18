package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"unicode"

	"github.com/ArthurCRodrigues/transcode-worker/internal/fsutil"
)

const fileHeader = `# transcode-worker configuration.
#
# Every key can also be set with an environment variable named WORKER_ plus the
# key in capitals (e.g. WORKER_NAS_MOUNT_PATH); environment variables win over
# this file. Durations accept "10s", "1m30s" or a plain number of seconds.
# Tip: write Windows paths in single quotes, e.g. 'Z:\media'.
`

// Write saves the config as a commented YAML file (used by `transcode-worker init`),
// creating parent directories. Permissions 0600 because it may hold auth_token.
//
// Values that equal this machine's automatic default (worker_id = hostname,
// temp_dir, state_dir) are written empty so the same file can be copied to
// every PC in the house; Load fills them in again.
func (c *Config) Write(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := fsutil.WriteFileAtomic(path, c.render(), 0o600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

// render produces the commented YAML document.
func (c *Config) render() []byte {
	out := *c
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	auto := map[string]string{} // key -> description of the automatic default
	if out.WorkerID == "" || out.WorkerID == host {
		out.WorkerID = ""
		auto["worker_id"] = "this computer's hostname (" + host + ")"
	}
	if def := DefaultTempDir(); out.TempDir == "" || out.TempDir == def {
		out.TempDir = ""
		auto["temp_dir"] = def
	}
	if def := DefaultStateDir(); out.StateDir == "" || out.StateDir == def {
		out.StateDir = ""
		auto["state_dir"] = def
	}

	var b strings.Builder
	b.WriteString(fileHeader)
	v := reflect.ValueOf(out)
	for _, f := range fields {
		b.WriteString("\n# ")
		b.WriteString(f.doc)
		if d, ok := auto[f.key]; ok {
			b.WriteString(" Empty = " + d + ".")
		}
		b.WriteString("\n")
		b.WriteString(f.key)
		b.WriteString(": ")
		b.WriteString(yamlValue(v.Field(f.index)))
		b.WriteString("\n")
	}
	return []byte(b.String())
}

// yamlValue formats one field as a YAML scalar that Load parses back exactly.
func yamlValue(fv reflect.Value) string {
	if fv.Type() == durationType {
		return quoteYAML(Duration(fv.Int()).String())
	}
	switch fv.Kind() {
	case reflect.Bool:
		return strconv.FormatBool(fv.Bool())
	case reflect.Int, reflect.Int64:
		return strconv.FormatInt(fv.Int(), 10)
	case reflect.Uint, reflect.Uint64:
		return strconv.FormatUint(fv.Uint(), 10)
	case reflect.Float64:
		return strconv.FormatFloat(fv.Float(), 'g', -1, 64)
	default:
		return quoteYAML(fv.String())
	}
}

// quoteYAML quotes a string for YAML. Single quotes are preferred because
// backslashes (Windows paths) need no escaping inside them; strings with
// non-printable characters fall back to double quotes, whose escapes are a
// superset of the ones strconv.Quote emits.
func quoteYAML(s string) string {
	if strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return strconv.Quote(s)
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
