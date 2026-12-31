//go:build !windows

package watcher

import (
	"os"
	"path/filepath"
	"testing"
)

func underWine() bool { return false }

// TestFSNotifyRenames checks that directories are watched under their new path
// even if a scan finds them there before the old one is removed.
func TestFSNotifyRenames(t *testing.T) {
	root := t.TempDir()
	in := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	w := start(t, Options{Mode: "fsnotify", Roots: []string{root}})
	defer w.Close()
	check(t, os.MkdirAll(in("a", "sub"), 0o700))
	check(t, w.AddRoot(root), w.AddDir(root), w.AddDir(in("a")), w.AddDir(in("a", "sub")))

	// Another directory takes the old name at once.
	check(t, os.Rename(in("a"), in("new")), os.Mkdir(in("a"), 0o700))
	check(t, w.AddDir(in("new")), w.AddDir(in("new", "sub")), w.AddDir(in("a")))
	w.RemoveDirs([]string{in("a", "sub")})
	for _, dir := range []string{"new", filepath.Join("new", "sub"), "a"} {
		write(t, in(dir, "x"))
		expect(t, w, "create in "+dir, "+"+in(dir, "x"))
	}

	// And back again, onto a path that is still being watched.
	check(t, os.Remove(in("a", "x")), os.Remove(in("a")), os.Rename(in("new"), in("a")))
	check(t, w.AddDir(in("a")), w.AddDir(in("a", "sub")))
	w.RemoveDirs([]string{in("new"), in("new", "sub")})
	for _, dir := range []string{"a", filepath.Join("a", "sub")} {
		write(t, in(dir, "y"))
		expect(t, w, "create in "+dir, "+"+in(dir, "y"))
	}
}

// TestRenamedAndDeleted checks that this does not count as lost notifications.
// fsnotify reports an error if a directory is gone by the time it wants to stop
// watching it because of the new name.
func TestRenamedAndDeleted(t *testing.T) {
	root := t.TempDir()
	in := func(name string) string { return filepath.Join(root, name) }
	w := start(t, Options{Mode: "fsnotify", Roots: []string{root}})
	defer w.Close()
	check(t, w.AddRoot(root), w.AddDir(root))
	for range 300 {
		check(t, os.Mkdir(in("a"), 0o700), w.AddDir(in("a")))
		check(t, os.Rename(in("a"), in("b")), os.Remove(in("b")))
	}
	write(t, in("last"))
	if trees := expect(t, w, "create", "+"+in("last")); trees != nil {
		t.Errorf("%q have to be scanned again", trees)
	}
}
