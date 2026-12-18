package media

import (
	"testing"
)

// Windows-specific path handling: drive-letter and UNC NAS roots, and
// Windows-only escape forms (other volumes, reserved device names).
func TestSharePathWindows(t *testing.T) {
	cases := []struct {
		root, in, want string // want "" = error
	}{
		{`Z:\`, "movies/a.mkv", `Z:\movies\a.mkv`},
		{`Z:\`, "/movies/a.mkv", `Z:\movies\a.mkv`},
		{`Z:\`, `Z:\movies\a.mkv`, `Z:\movies\a.mkv`},    // absolute inside root (compat)
		{`Z:\media`, `z:\media\a.mkv`, `Z:\media\a.mkv`}, // volumes compare case-insensitively
		{`Z:\`, `C:\Windows\system.ini`, ""},
		{`Z:\`, `C:x`, ""},
		{`Z:\`, `..\x`, ""},
		{`Z:\`, `NUL`, ""},
		{`Z:\`, `movies\COM1`, ""},
		{`Z:\`, `movies/a:stream`, ""}, // alternate data streams
		{`\\nas\media`, "movies/a.mkv", `\\nas\media\movies\a.mkv`},
		{`\\nas\media`, `\\nas\media\movies\a.mkv`, `\\nas\media\movies\a.mkv`},
		{`\\nas\media`, `\\other\share\a.mkv`, ""},
		{`\\nas\media`, `\\nas\media\..\secret\a.mkv`, `\\nas\media\secret\a.mkv`}, // ".." cannot climb above a UNC share
		{`\\nas\media`, `/movies/../../x`, ""},
	}
	for _, c := range cases {
		got, err := sharePath(c.root, c.in, false)
		if c.want == "" {
			if err == nil {
				t.Errorf("sharePath(%q, %q) = %q, want error", c.root, c.in, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("sharePath(%q, %q) = %q, %v; want %q", c.root, c.in, got, err, c.want)
		}
	}
}

func TestShareURLWindows(t *testing.T) {
	cases := []struct{ root, abs, want string }{
		{`Z:\`, `Z:\processed\movie\master.m3u8`, "/processed/movie/master.m3u8"},
		{`\\nas\media`, `\\nas\media\processed\720p\index.m3u8`, "/processed/720p/index.m3u8"},
	}
	for _, c := range cases {
		got, err := ShareURL(c.root, c.abs)
		if err != nil || got != c.want {
			t.Errorf("ShareURL(%q, %q) = %q, %v; want %q", c.root, c.abs, got, err, c.want)
		}
	}
	if _, err := ShareURL(`Z:\`, `C:\x`); err == nil {
		t.Error("other volume: expected error")
	}
}
