package scanner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/GuHuiX0/everything/internal/fspath"
)

func abs(slash string) string {
	if runtime.GOOS == "windows" {
		return "C:" + filepath.FromSlash(slash)
	}
	return slash
}

func mustIgnore(t testing.TB, rules ...string) *Ignore {
	t.Helper()
	ig, err := NewIgnore(rules)
	if err != nil {
		t.Fatal(err)
	}
	return ig
}

func TestIgnore(t *testing.T) {
	ig := mustIgnore(t, ".git/", "Node_Modules/", "Thumbs.db", "*.tmp", "~$*", "cache-?/", abs("/data/Build/Out"))
	for _, c := range []struct {
		dir, name string
		isDir     bool
		want      bool
	}{
		{"/x", ".git", true, true},
		{"/x", ".git", false, false}, // a worktree has a file of that name
		{"/x", ".gitignore", false, false},
		{"/x", "node_modules", true, true},
		{"/x", "THUMBS.DB", false, true},
		{"/x", "a.TMP", false, true},
		{"/x", "a.tmp", true, true},
		{"/x", "a.tmpl", false, false},
		{"/x", "~$plan.docx", false, true},
		{"/x", "cache-1", true, true},
		{"/x", "cache-10", true, false},
		{"/data/build", "out", true, true},
		{"/data/other", "out", true, false},
	} {
		if got := ig.Match(abs(c.dir), c.name, c.isDir); got != c.want {
			t.Errorf("Match(%s, %s, %v) = %v", c.dir, c.name, c.isDir, got)
		}
	}
	for path, want := range map[string]bool{
		"/data":                         false,
		"/data/src/main.go":             false,
		"/data/src/node_modules/x/y.js": true,
		"/data/build/OUT/a/b":           true,
		"/data/x.tmp/y":                 true,
		"/elsewhere/.git/config":        false, // not below the root
	} {
		if got := ig.Below(abs("/data"), abs(path), false); got != want {
			t.Errorf("Below(%s) = %v", path, got)
		}
	}
	for _, bad := range []string{"", "/", "a/b", "[x"} {
		if _, err := NewIgnore([]string{bad}); err == nil {
			t.Errorf("rule %q accepted", bad)
		}
	}
}

func write(t testing.TB, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestList(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "File.txt"))
	write(t, filepath.Join(root, "sub", "inner.txt"))
	write(t, filepath.Join(root, ".git", "config"))
	write(t, filepath.Join(root, "x.tmp"))
	links := 0
	for link, target := range map[string]string{"loop": root, "filelink": filepath.Join(root, "File.txt"), "dangling": "nowhere"} {
		os.Symlink(target, filepath.Join(root, link))
		if _, err := os.Lstat(filepath.Join(root, link)); err == nil { // Wine only pretends to create them
			links++
		}
	}
	if links == 0 {
		t.Log("cannot create symbolic links here, that part is not tested")
	}
	when := time.Unix(1_700_000_000, 123_456_700)
	if err := os.Chtimes(root, when, when); err != nil {
		t.Fatal(err)
	}
	l, err := List(root, mustIgnore(t, ".git/", "*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if l.MTime != when.UnixNano() {
		t.Errorf("modification time of the directory is %v, want %v", time.Unix(0, l.MTime), when)
	}
	var got []string
	for _, e := range l.Entries {
		got = append(got, fmt.Sprintf("%s %d %v", e.Name, e.Size, e.IsDir))
		if e.MTime <= 0 {
			t.Errorf("%s has no modification time", e.Name)
		}
	}
	slices.Sort(got)
	if want := []string{"File.txt 5 false", "sub 0 true"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if !reflect.DeepEqual(l.Subdirs, []string{"sub"}) {
		t.Errorf("subdirs = %q", l.Subdirs)
	}

	for _, e := range l.Entries {
		s, ok, descend, err := Stat(filepath.Join(root, e.Name), mustIgnore(t))
		if err != nil || !ok || descend != e.IsDir || s != e {
			t.Errorf("Stat = %+v %v %v %v, List has %+v", s, ok, descend, err, e)
		}
	}
	if links > 0 {
		if _, ok, _, err := Stat(filepath.Join(root, "loop"), mustIgnore(t)); ok || err != nil {
			t.Errorf("Stat of a link: %v %v", ok, err)
		}
	}
	if _, err := List(filepath.Join(root, "missing"), mustIgnore(t)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing directory: %v", err)
	}
	if _, err := List(filepath.Join(root, "File.txt"), mustIgnore(t)); err == nil {
		t.Error("listing a file succeeded")
	}
}

func TestListLongPath(t *testing.T) {
	dir := t.TempDir()
	for range 12 {
		dir = filepath.Join(dir, strings.Repeat("d", 40))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Skip("system does not support long paths:", err)
	}
	write(t, filepath.Join(dir, "f"))
	if l, err := List(dir, mustIgnore(t)); err != nil || len(l.Entries) != 1 {
		t.Errorf("%d characters: %v %v", len(dir), l, err)
	}
}

func TestListDenied(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a user that can be denied access")
	}
	dir := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(dir, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if _, err := List(dir, mustIgnore(t)); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("err = %v", err)
	}
}

// tree is an imaginary directory tree of the given depth and width.
func tree(dir string, depth, width int) []string {
	if strings.Count(dir, "/") >= depth {
		return nil
	}
	var out []string
	for i := range width {
		out = append(out, fmt.Sprintf("%s/%d", dir, i))
	}
	return out
}

func TestWalker(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	w := NewWalker(4, func(dir string) []string {
		mu.Lock()
		seen[dir]++
		mu.Unlock()
		return tree(dir, 5, 5)
	})
	defer w.Close()
	a, b, empty := w.Walk("a"), w.Walk("b", "c"), w.Walk()
	<-a.Done()
	<-b.Done()
	<-empty.Done()
	if want := 1 + 5 + 25 + 125 + 625 + 3125; a.Dirs() != want || b.Dirs() != 2*want || len(seen) != 3*want {
		t.Errorf("visited %d and %d directories, %d different ones", a.Dirs(), b.Dirs(), len(seen))
	}
	for dir, n := range seen {
		if n != 1 {
			t.Errorf("%s visited %d times", dir, n)
		}
	}
}

func TestIdentify(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "dir")
	identify := func() fs.FileInfo {
		t.Helper()
		fi, err := Identify(dir)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	os.Mkdir(dir, 0o700)
	first := identify()
	os.WriteFile(filepath.Join(dir, "x"), nil, 0o600)
	if !os.SameFile(first, identify()) {
		t.Error("a directory should not change its identity when something is added")
	}
	if err := os.Rename(dir, filepath.Join(base, "moved")); err != nil {
		t.Fatal(err)
	}
	if _, err := Identify(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing directory: %v", err)
	}
	os.Mkdir(dir, 0o700)
	if os.SameFile(first, identify()) {
		t.Error("another directory of the same name should have a different identity")
	}
	if _, err := Identify(filepath.Join(base, "moved", "x")); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("file: %v", err)
	}
}

func TestWalkerClose(t *testing.T) {
	var visits atomic.Int64
	started := make(chan struct{})
	var once sync.Once
	w := NewWalker(3, func(dir string) []string {
		once.Do(func() { close(started) })
		visits.Add(1)
		return tree(dir, 1<<30, 3) // endless
	})
	j := w.Walk("a")
	<-started
	w.Close()
	<-j.Done()
	n := visits.Load()
	<-w.Walk("late").Done()
	if visits.Load() != n {
		t.Error("work was done after Close")
	}
}

func BenchmarkIgnore(b *testing.B) {
	ig := mustIgnore(b, ".git/", "node_modules/", "AppData/", "*.tmp", "~$*", "Thumbs.db", abs("/x/y"))
	names := []string{"Quarterly Report.docx", "main.go", "IMG_2024.JPG", "index.html"}
	dir := fspath.Join(abs("/home/kim"), "docs")
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		ig.Match(dir, names[i%len(names)], false)
	}
}
