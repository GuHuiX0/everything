package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, json string) (Config, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte(json), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(dir)
}

func TestDefaults(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new")
	c, err := Load(dir)
	home, _ := os.UserHomeDir()
	if err != nil || !reflect.DeepEqual(c.Roots, []string{home}) || c.DataDir != dir {
		t.Fatalf("%+v, %v", c, err)
	}
	path, err := Create(dir, nil)
	if err != nil || path != Path(dir) {
		t.Fatal(path, err)
	}
	again, err := Load(dir)
	if err != nil || !reflect.DeepEqual(again, c) {
		t.Errorf("written defaults differ:\n%+v\n%+v\n%v", again, c, err)
	}
	if _, err := Create(dir, nil); !errors.Is(err, fs.ErrExist) {
		t.Errorf("existing file overwritten: %v", err)
	}
}

func TestCreate(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	if err := os.Mkdir("R&D", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("file", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(base, "data")
	for _, wrong := range []string{"missing", "file"} {
		if _, err := Create(data, []string{"R&D", wrong}); err == nil {
			t.Errorf("%s accepted", wrong)
		}
	}
	if _, err := os.Stat(data); err == nil {
		t.Error("something was written for wrong arguments")
	}
	path, err := Create(data, []string{"R&D"})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "R&D") {
		t.Errorf("path is not readable: %s", b)
	}
	c, err := Load(data)
	if err != nil || len(c.Roots) != 1 || filepath.Base(c.Roots[0]) != "R&D" || !filepath.IsAbs(c.Roots[0]) {
		t.Errorf("roots = %q, %v", c.Roots, err)
	}
}

func TestLoad(t *testing.T) {
	base := t.TempDir()
	t.Setenv("QFIND_TEST", base)
	ref := "$QFIND_TEST"
	if runtime.GOOS == "windows" {
		ref = "%QFIND_TEST%"
	}
	c, err := load(t, "\ufeff"+`{
		"roots": ["`+ref+`/a/", "`+ref+`/a/b", "`+ref+`/a/skip/deep", "`+ref+`/a", "`+ref+`/abc"],
		"ignore": ["skip/", "~$*", "`+ref+`/a/out/"],
		"rescan_interval": "90s"
	}`)
	if err != nil {
		t.Fatal(err)
	}
	// a/b is part of a, but a/skip/deep would not be found that way.
	want := []string{filepath.Join(base, "a", "skip", "deep"), filepath.Join(base, "abc"), filepath.Join(base, "a")}
	if !reflect.DeepEqual(c.Roots, want) {
		t.Errorf("roots %q, want %q", c.Roots, want)
	}
	if want := []string{"skip/", "~$*", filepath.Join(base, "a", "out")}; !reflect.DeepEqual(c.Ignore, want) {
		t.Errorf("ignore %q, want %q", c.Ignore, want)
	}
	if time.Duration(c.RescanInterval) != 90*time.Second || c.SaveInterval != Default().SaveInterval {
		t.Errorf("intervals %v, %v", time.Duration(c.RescanInterval), time.Duration(c.SaveInterval))
	}
}

func TestLoadErrors(t *testing.T) {
	ref := "$QFIND_UNSET"
	if runtime.GOOS == "windows" {
		ref = "%QFIND_UNSET%"
	}
	for json, want := range map[string]string{
		`{"rots": []}`:                 "unknown field",
		`{"roots": []}`:                "no roots",
		`{"roots": ["` + ref + `/x"]}`: "QFIND_UNSET is not set",
		`{"ignore": ["[a"]}`:           "syntax error",
		`{"watch": "sometimes"}`:       "watch must be",
		`{"workers": 0}`:               "workers",
		`{"save_interval": "0s"}`:      "save_interval",
		`{"rescan_interval": "-1s"}`:   "negative",
		`{"listen": "0.0.0.0:80"}`:     "not a loopback",
		`{"listen": ":80"}`:            "not a loopback",
		`{"listen": "example.com:80"}`: "not a loopback",
		`{"listen": "192.168.1.5:80"}`: "not a loopback",
	} {
		if _, err := load(t, json); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", json, err, want)
		}
	}
	for _, addr := range []string{"[::1]:80", "127.0.0.1:0", ""} {
		if c, err := load(t, `{"listen": "`+addr+`"}`); err != nil || c.Listen != addr {
			t.Errorf("listen %q: %q, %v", addr, c.Listen, err)
		}
	}
}
