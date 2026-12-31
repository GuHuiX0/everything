// Package config loads the settings and turns them into clean, absolute paths.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/GuHuiX0/everything/internal/fspath"
	"github.com/GuHuiX0/everything/internal/scanner"
)

// Config is the contents of config.json.
type Config struct {
	// Roots are the directories to index. %VARIABLES% (Windows), $VARIABLES
	// (elsewhere) and a leading ~ are expanded.
	Roots []string `json:"roots"`

	// Ignore lists what to leave out, see scanner.Ignore for the syntax.
	// Variables are expanded in paths.
	Ignore []string `json:"ignore"`

	// Watch selects how changes are noticed: "auto", "recursive", "fsnotify"
	// or "off". See package watcher for the difference.
	Watch string `json:"watch"`

	// MaxWatches limits the number of directories the fsnotify watcher opens.
	// The rest is only kept up to date by the periodic rescan.
	MaxWatches int `json:"max_watches"`

	// RescanInterval is the time between complete comparisons with the disk, a
	// safety net under the watcher. 0 turns them off.
	RescanInterval Duration `json:"rescan_interval"`

	// SaveInterval is how often changes are written to the snapshot.
	SaveInterval Duration `json:"save_interval"`

	// Workers is the number of directories read at the same time.
	Workers int `json:"workers"`

	// Listen is the address of the HTTP interface. It must be a loopback
	// address; port 0 picks a free one. If it is empty there is no interface,
	// and other instances only see what was saved last.
	Listen string `json:"listen"`

	// DataDir is where the snapshot and everything else is kept. It is not
	// part of the file because the file itself is in it.
	DataDir string `json:"-"`
}

// Duration is a time.Duration that is written like "30s" in JSON.
type Duration time.Duration

func (d Duration) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err == nil && v < 0 {
		err = errors.New("duration is negative")
	}
	*d = Duration(v)
	return err
}

// Default returns the settings used where config.json says nothing.
func Default() Config {
	home := "~"
	if runtime.GOOS == "windows" {
		home = "%USERPROFILE%"
	}
	return Config{
		Roots: []string{home},
		Ignore: []string{
			".git/", ".hg/", ".svn/", ".vs/",
			"node_modules/", "__pycache__/", ".venv/", ".tox/", ".terraform/",
			".cache/", ".gradle/", ".m2/", ".npm/", ".nuget/", ".cargo/",
			"AppData/", "$RECYCLE.BIN/", "System Volume Information/",
			"desktop.ini", "Thumbs.db", "~$*", "*.tmp",
		},
		Watch:          "auto",
		MaxWatches:     defaultMaxWatches,
		RescanInterval: Duration(time.Hour),
		SaveInterval:   Duration(30 * time.Second),
		Workers:        min(8, max(2, runtime.NumCPU()/2)),
		Listen:         "127.0.0.1:0",
	}
}

// DefaultDataDir is %LOCALAPPDATA%\qfind, or its equivalent on other systems.
// It belongs to the user and is not synchronised to other machines.
func DefaultDataDir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "qfind"), nil
}

// Path returns where the config file of a data directory is.
func Path(dataDir string) string { return filepath.Join(dataDir, "config.json") }

// Load reads the config file in dataDir. Settings that are not in it, or all of
// them if there is no file, have their default.
func Load(dataDir string) (Config, error) {
	c := Default()
	c.DataDir = dataDir
	path := Path(dataDir)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, c.Resolve()
	}
	if err != nil {
		return c, err
	}
	// Editors on Windows like to put a byte order mark at the start.
	d := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))))
	d.DisallowUnknownFields() // a typo should not silently do nothing
	c.Roots, c.Ignore = nil, nil
	err = d.Decode(&c)
	if c.Roots == nil {
		c.Roots = Default().Roots
	}
	if c.Ignore == nil {
		c.Ignore = Default().Ignore
	}
	if err == nil {
		err = c.Resolve()
	}
	if err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Create writes a config file with the default settings to start from, and
// returns its path. If there are any dirs they become the roots. It does not
// touch an existing file.
func Create(dataDir string, dirs []string) (string, error) {
	path := Path(dataDir)
	c := Default()
	if len(dirs) > 0 {
		c.Roots = nil
	}
	for _, d := range dirs {
		abs, err := filepath.Abs(d)
		if err != nil {
			return path, err
		}
		if fi, err := os.Stat(abs); err != nil {
			return path, err
		} else if !fi.IsDir() {
			return path, fmt.Errorf("%s is not a directory", abs)
		}
		c.Roots = append(c.Roots, abs)
	}
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false) // paths with & should stay readable
	e.SetIndent("", "  ")
	if err := e.Encode(c); err != nil {
		return path, err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return path, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return path, err
	}
	_, err = f.Write(b.Bytes())
	return path, errors.Join(err, f.Close())
}

// Resolve expands and checks all settings. Afterwards the roots are clean,
// absolute and sorted by length, the longest first.
func (c *Config) Resolve() error {
	for i, r := range c.Ignore {
		if isPathRule(r) {
			p, err := expand(r)
			if err != nil {
				return fmt.Errorf("ignore rule %q: %w", r, err)
			}
			c.Ignore[i] = realName(filepath.Clean(p))
		}
	}
	ig, err := scanner.NewIgnore(c.Ignore)
	if err != nil {
		return err
	}

	var roots []string
	for _, r := range c.Roots {
		p, err := expand(r)
		if err == nil && p == "" {
			err = errors.New("empty path")
		}
		if err == nil {
			p, err = filepath.Abs(p)
		}
		if err != nil {
			return fmt.Errorf("root %q: %w", r, err)
		}
		roots = append(roots, realName(p))
	}
	// A root inside another one is indexed anyway - unless an ignored directory
	// lies in between, as in %USERPROFILE% and %USERPROFILE%\AppData\Roaming\X.
	// Then it stays, and being sorted first it is the one paths belong to.
	c.Roots = nil
	for i, r := range roots {
		covered := slices.ContainsFunc(roots[:i], func(o string) bool { return fspath.Equal(o, r) })
		for _, o := range roots {
			if _, inside := fspath.Rel(o, r); inside && !fspath.Equal(o, r) && !ig.Below(o, r, true) {
				covered = true
			}
		}
		if !covered {
			c.Roots = append(c.Roots, r)
		}
	}
	if len(c.Roots) == 0 {
		return errors.New("no roots configured")
	}
	slices.SortStableFunc(c.Roots, func(a, b string) int { return len(b) - len(a) })

	switch c.Watch {
	case "auto", "recursive", "fsnotify", "off":
	default:
		return fmt.Errorf(`watch must be "auto", "recursive", "fsnotify" or "off", not %q`, c.Watch)
	}
	if c.Workers < 1 || c.MaxWatches < 0 {
		return errors.New("workers must be at least 1 and max_watches must not be negative")
	}
	if c.SaveInterval <= 0 {
		return errors.New("save_interval must be positive")
	}
	if c.Listen == "" {
		return nil
	}
	return checkLoopback(c.Listen)
}

// checkLoopback makes sure that an address can only be reached from this
// machine.
func checkLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("listen: %q is not a loopback address such as 127.0.0.1", host)
	}
	return nil
}

// isPathRule tells paths from names. A variable is a path even if nothing comes
// after it, as in %TEMP%.
func isPathRule(rule string) bool {
	rule = strings.TrimRight(filepath.ToSlash(rule), "/")
	return strings.Contains(rule, "/") ||
		runtime.GOOS == "windows" && len(rule) > 2 && rule[0] == '%' && rule[len(rule)-1] == '%'
}

// realName replaces 8.3 short names if path exists. %TEMP% often has one, such as
// C:\Users\FIRSTN~1. Paths are compared as text, so it matters how they are
// written.
func realName(path string) string {
	path, _ = fspath.Long(filepath.VolumeName(path)+string(fspath.Sep), path)
	return path
}

// expand replaces a leading ~ and environment variables. A variable that is not
// set is an error, otherwise %TPYO%\src would quietly become \src.
func expand(path string) (string, error) {
	path = filepath.FromSlash(path)
	if path == "~" || strings.HasPrefix(path, "~"+string(fspath.Sep)) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = home + path[1:]
	}
	var missing error
	lookup := func(name string) string {
		v, ok := os.LookupEnv(name)
		if !ok {
			missing = fmt.Errorf("environment variable %s is not set", name)
		}
		return v
	}
	if runtime.GOOS != "windows" {
		path = os.Expand(path, lookup)
		return path, missing
	}
	// $ is an ordinary character in Windows paths, variables look like %THIS%.
	var out strings.Builder
	for {
		before, rest, ok := strings.Cut(path, "%")
		name, after, closed := strings.Cut(rest, "%")
		if !ok || !closed || name == "" {
			out.WriteString(path)
			return out.String(), missing
		}
		out.WriteString(before)
		out.WriteString(lookup(name))
		path = after
	}
}
