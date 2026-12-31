package fspath

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRaw(t *testing.T) {
	for in, want := range map[string]string{
		`C:\Users\kim\notes.`: `\\?\C:\Users\kim\notes.`,
		`D:\`:                 `\\?\D:\`,
		`\\server\share\x`:    `\\?\UNC\server\share\x`,
		`\\?\Volume{0-0}\x`:   `\\?\Volume{0-0}\x`,
	} {
		if got := Raw(in); got != want {
			t.Errorf("Raw(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLong(t *testing.T) {
	// The short forms of these have a digit after the ~, under Wine as well.
	const name, file = "first.lastname14", "file~1.with a long name"
	base := t.TempDir()
	dir := filepath.Join(base, name)
	full := filepath.Join(dir, name, file)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{full, filepath.Join(base, "x~y")} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if s, d := short(t, full), short(t, dir); s == full {
		t.Log("this volume has no short names")
	} else {
		if got, ok := Long(d, s); !ok || got != filepath.Join(d, name, file) {
			t.Errorf("Long(%q, %q) = %q, %v", d, s, got, ok)
		}
		if got, ok := Long(d, d); !ok || got != d {
			t.Errorf("Long(%q, %q) = %q, %v", d, d, got, ok)
		}
		drive := filepath.VolumeName(s) + `\`
		if got, ok := Long(drive, s); !ok || !strings.HasSuffix(got, full[len(base):]) {
			t.Errorf("Long(%q, %q) = %q, %v", drive, s, got, ok)
		}
	}
	for _, c := range []struct {
		path string
		ok   bool
	}{
		{full, true},
		{filepath.Join(base, "x~y"), true},
		{filepath.Join(base, "missing"), true}, // cannot be a short name
		{filepath.Join(base, "missing~"), true},
		{filepath.Join(base, "missing~x"), true},
		{filepath.Join(base, "MISSIN~1"), false},
		{filepath.Join(base, "x~y", "~MISSI~1.TXT"), false},
	} {
		if got, ok := Long(base, c.path); ok != c.ok || got != c.path {
			t.Errorf("Long(%q, %q) = %q, %v, want %v", base, c.path, got, ok, c.ok)
		}
	}
}

func short(t *testing.T, path string) string {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, 1024)
	n, err := windows.GetShortPathName(p, &buf[0], uint32(len(buf)))
	if err != nil {
		t.Fatal(err)
	}
	return windows.UTF16ToString(buf[:n])
}
