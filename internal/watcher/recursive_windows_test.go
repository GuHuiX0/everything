package watcher

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// underWine is true if these tests do not run on real Windows. Wine reports
// changes in a renamed directory under its old name.
func underWine() bool {
	return windows.NewLazySystemDLL("ntdll.dll").NewProc("wine_get_version").Find() == nil
}

func TestLongName(t *testing.T) {
	dir := t.TempDir()
	long, _ := longName(dir) // TEMP itself may be a short name
	check(t, os.Mkdir(filepath.Join(dir, "a long directory name"), 0o700))
	write(t, filepath.Join(dir, "a long directory name", "file~1.with a long name"))
	write(t, filepath.Join(dir, "x~y"))

	short := func(path string) string {
		p, err := windows.UTF16PtrFromString(path)
		check(t, err)
		buf := make([]uint16, 1024)
		n, err := windows.GetShortPathName(p, &buf[0], uint32(len(buf)))
		check(t, err)
		return windows.UTF16ToString(buf[:n])
	}
	full := filepath.Join(long, "a long directory name", "file~1.with a long name")
	if s := short(full); s == full {
		t.Log("this volume has no short names")
	} else if got, ok := longName(s); !ok || got != full {
		t.Errorf("longName(%q) = %q, %v", s, got, ok)
	}
	for _, c := range []struct {
		path string
		ok   bool
	}{
		{full, true},
		{filepath.Join(long, "x~y"), true},
		{filepath.Join(long, "missing"), true}, // cannot be a short name
		{filepath.Join(long, "missing~"), true},
		{filepath.Join(long, "missing~x"), true},
		{filepath.Join(long, "MISSIN~1"), false},
		{filepath.Join(long, "x~y", "~MISSI~1.TXT"), false},
	} {
		if got, ok := longName(c.path); ok != c.ok || got != c.path {
			t.Errorf("longName(%q) = %q, %v, want %v", c.path, got, ok, c.ok)
		}
	}
}

// TestShortNames checks what is reported if a program uses short names.
func TestShortNames(t *testing.T) {
	root, _ := longName(t.TempDir())
	check(t, os.MkdirAll(filepath.Join(root, "a long directory name"), 0o700))
	w := start(t, Options{Mode: "off", Roots: []string{root}, Ignore: func(_, p string) bool {
		return filepath.Base(p) == "ignored"
	}})
	defer w.Close()
	w.changed(root, filepath.Join(root, "a long directory name", "GONE~1.TXT"), false)
	b := <-w.Batches()
	if len(b.Dirs) != 1 || b.Dirs[0].Path != filepath.Join(root, "a long directory name") || b.Changes != nil {
		t.Errorf("got %+v", b)
	}
	w.changed(root, filepath.Join(root, "GONE~1", "GONE~2", "x"), false)
	b = <-w.Batches()
	if len(b.Dirs) != 1 || b.Dirs[0].Path != root || b.Changes != nil {
		t.Errorf("got %+v", b)
	}
	gone := filepath.Join(root, "ROOT~1") // must not end up above the root
	w.changed(gone, filepath.Join(gone, "GONE~1", "x"), false)
	w.changed(root, filepath.Join(root, "x"), false)
	b = <-w.Batches()
	if len(b.Dirs) != 0 || len(b.Changes) != 1 {
		t.Errorf("got %+v", b)
	}
}

// TestFSNotifyRenames checks that the root is scanned again, with new watches,
// when fsnotify can no longer be trusted to report the right paths.
func TestFSNotifyRenames(t *testing.T) {
	for _, c := range []struct{ name, from, to string }{
		{"moved", "a", filepath.Join("b", "a")},
		{"sibling with the same beginning", "New folder", "docs"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			w := start(t, Options{Mode: "fsnotify", Roots: []string{root}})
			defer w.Close()
			watch := func() {
				t.Helper()
				check(t, w.AddRoot(root), w.AddDir(root))
				for _, name := range []string{"a", "b", "New folder (2)", "New folder"} {
					os.Mkdir(filepath.Join(root, name), 0o700)
					check(t, w.AddDir(filepath.Join(root, name)))
				}
			}
			watch()
			from, to := filepath.Join(root, c.from), filepath.Join(root, c.to)
			check(t, os.Rename(from, to))
			trees := expect(t, w, "rename", "+"+to)
			w.RemoveDirs([]string{from})
			check(t, w.AddDir(to))
			if trees == nil {
				waitTree(t, w, root)
			}

			w.RemoveRoot(root)
			watch()
			check(t, w.AddDir(to))
			for _, dir := range []string{to, filepath.Join(root, "New folder (2)")} {
				write(t, filepath.Join(dir, "x"))
				expect(t, w, "create", "+"+filepath.Join(dir, "x"))
			}
		})
	}
}
