package scanner

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/GuHuiX0/everything/internal/fspath"
)

// info is what the os package returns for the different kinds of reparse
// points. Creating most of them needs OneDrive or special privileges.
type info struct {
	mode  fs.FileMode
	attrs uint32
}

func (i info) Name() string       { return "x" }
func (i info) Size() int64        { return 0 }
func (i info) Mode() fs.FileMode  { return i.mode }
func (i info) ModTime() time.Time { return time.Time{} }
func (i info) IsDir() bool        { return i.mode.IsDir() }
func (i info) Sys() any           { return &syscall.Win32FileAttributeData{FileAttributes: i.attrs} }

func TestClassify(t *testing.T) {
	const dir, reparse = windows.FILE_ATTRIBUTE_DIRECTORY, windows.FILE_ATTRIBUTE_REPARSE_POINT
	for _, c := range []struct {
		what          string
		info          info
		keep, descend bool
	}{
		{"file", info{0o666, windows.FILE_ATTRIBUTE_ARCHIVE}, true, false},
		{"directory", info{fs.ModeDir | 0o777, dir}, true, true},
		{"symbolic link to a file", info{fs.ModeSymlink | 0o666, reparse}, false, false},
		{"symbolic link to a directory", info{fs.ModeSymlink | 0o666, dir | reparse}, false, false},
		{"junction or mount point", info{fs.ModeIrregular | 0o666, dir | reparse}, false, false},
		{"OneDrive directory", info{fs.ModeDir | fs.ModeIrregular | 0o777, dir | reparse}, true, true},
		{"OneDrive file", info{fs.ModeIrregular | 0o666, windows.FILE_ATTRIBUTE_ARCHIVE | reparse}, true, false},
		{"directory that exists only in the cloud", info{fs.ModeDir | 0o777, dir | windows.FILE_ATTRIBUTE_RECALL_ON_OPEN}, true, false},
	} {
		if keep, descend := classify(c.info); keep != c.keep || descend != c.descend {
			t.Errorf("%s: keep %v, descend %v", c.what, keep, descend)
		}
	}
}

// TestJunction makes a directory contain itself.
func TestJunction(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "real", "f"))
	link := filepath.Join(root, "junction")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, root).CombinedOutput()
	if _, missing := os.Stat(filepath.Join(link, "real", "f")); missing != nil {
		t.Skipf("cannot create junctions here: %v %s", err, out) // Wine
	}
	defer os.Remove(link)
	ig := mustIgnore(t)
	l, err := List(root, ig)
	if err != nil || len(l.Entries) != 1 || len(l.Subdirs) != 1 || l.Subdirs[0] != "real" {
		t.Errorf("got %+v, %v", l, err)
	}
	if e, ok, descend, err := Stat(link, ig); err != nil || ok || descend {
		t.Errorf("got %+v, %v, %v, %v", e, ok, descend, err)
	}
}

// TestOddNames reads files that most programs cannot open, because Windows
// normally turns their paths into something else.
func TestOddNames(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("long", 40), strings.Repeat("name", 40), "notes.")
	if err := os.MkdirAll(fspath.Raw(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	names := []string{"aux", "dot.", "space ", "normal.txt"}
	for _, name := range names {
		if err := os.WriteFile(fspath.Raw(fspath.Join(dir, name)), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ig := mustIgnore(t)
	l, err := List(dir, ig)
	if err != nil || len(l.Entries) != len(names) {
		t.Fatalf("got %v, %v", l, err)
	}
	for _, name := range names {
		e, ok, _, err := Stat(fspath.Join(dir, name), ig)
		if err != nil || !ok || e.Name != name || e.Size != int64(len(name)) {
			t.Errorf("%q: got %+v, %v, %v", name, e, ok, err)
		}
	}
	if err := os.RemoveAll(fspath.Raw(filepath.Dir(dir))); err != nil {
		t.Error(err)
	}
}
