package watcher

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// underWine is true if these tests do not run on real Windows. Wine reports
// changes in a renamed directory under its old name.
func underWine() bool {
	return windows.NewLazySystemDLL("ntdll.dll").NewProc("wine_get_version").Find() == nil
}

// TestParse decodes what Windows reports when a directory is renamed and then
// used under its new name, which cannot be provoked under Wine.
func TestParse(t *testing.T) {
	root := t.TempDir()
	w := start(t, Options{Mode: "off", Roots: []string{root}})
	defer w.Close()

	var buf []byte
	last := 0
	for _, rec := range []struct {
		action uint32
		name   string
	}{
		{windows.FILE_ACTION_REMOVED, `odd`}, // the next record has to be aligned
		{windows.FILE_ACTION_RENAMED_OLD_NAME, `dir`},
		{windows.FILE_ACTION_RENAMED_NEW_NAME, `new dir`},
		{windows.FILE_ACTION_ADDED, `new dir\sub\ü 😀.txt`},
		{windows.FILE_ACTION_MODIFIED, `new dir\sub\ü 😀.txt`},
		{windows.FILE_ACTION_MODIFIED, `new dir\sub`},
	} {
		for len(buf)%4 != 0 {
			buf = append(buf, 0)
		}
		if len(buf) > 0 {
			binary.LittleEndian.PutUint32(buf[last:], uint32(len(buf)-last))
		}
		last = len(buf)
		name := utf16.Encode([]rune(rec.name))
		buf = binary.LittleEndian.AppendUint32(buf, 0)
		buf = binary.LittleEndian.AppendUint32(buf, rec.action)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(2*len(name)))
		for _, u := range name {
			buf = binary.LittleEndian.AppendUint16(buf, u)
		}
	}
	r := &rootWatch{root: root, buf: make([]uint32, len(buf)/4+1)}
	copy(unsafe.Slice((*byte)(unsafe.Pointer(&r.buf[0])), len(buf)), buf)

	r.parse(uint32(len(buf)), w)
	b := <-w.Batches()
	got := map[string]bool{}
	for _, c := range b.Changes {
		rel, _ := filepath.Rel(root, c.Path)
		got[rel] = c.Created
	}
	want := map[string]bool{"odd": false, "dir": false, "new dir": true, `new dir\sub\ü 😀.txt`: true, `new dir\sub`: false}
	if !reflect.DeepEqual(got, want) || b.Dirs != nil || b.Trees != nil {
		t.Errorf("got %v and %+v, want %v", got, b, want)
	}

	r.parse(uint32(len(buf))-4, w) // the last name is cut off
	if b := <-w.Batches(); len(b.Trees) != 1 || b.Trees[0] != root {
		t.Errorf("damaged records: %+v", b)
	}
}

// shortName returns the 8.3 form of a path if the volume has such names.
func shortName(t *testing.T, path string) string {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	check(t, err)
	buf := make([]uint16, 1024)
	n, err := windows.GetShortPathName(p, &buf[0], uint32(len(buf)))
	check(t, err)
	return windows.UTF16ToString(buf[:n])
}

// TestShortNames checks that changes are reported under the real names, except
// that the root stays as it was given.
func TestShortNames(t *testing.T) {
	for _, mode := range modes() {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			// The short forms of these have a digit after the ~, under Wine as well.
			long := filepath.Join(t.TempDir(), "first.lastname14")
			check(t, os.Mkdir(long, 0o700))
			root := shortName(t, long)
			sub := filepath.Join(root, "first.lastname15")
			file := filepath.Join(sub, "file~1.with a long name")

			w := start(t, Options{Mode: mode, Roots: []string{root}})
			defer w.Close()
			check(t, w.AddRoot(root), w.AddDir(root), os.Mkdir(sub, 0o700), w.AddDir(sub))
			write(t, filepath.Join(shortName(t, sub), filepath.Base(file)))
			expect(t, w, "create", "+"+file)
			check(t, os.Remove(shortName(t, file)))
			expect(t, w, "delete", file)
		})
	}
}

// TestGoneShortNames checks what is reported for a short name if there is no way
// to find out what it stood for.
func TestGoneShortNames(t *testing.T) {
	root := t.TempDir()
	dir, gone := filepath.Join(root, "a long directory name"), filepath.Join(root, "ROOT~1")
	check(t, os.Mkdir(dir, 0o700))
	w := start(t, Options{Mode: "off", Roots: []string{root, gone}})
	defer w.Close()
	for _, c := range []struct{ root, path, list string }{
		{root, filepath.Join(dir, "GONE~1.TXT"), dir},
		{root, filepath.Join(root, "GONE~1", "GONE~2", "x"), root},
		{gone, filepath.Join(gone, "GONE~1", "x"), gone}, // and nothing above it
	} {
		w.changed(c.root, c.path, false)
		b := <-w.Batches()
		if len(b.Dirs) != 1 || b.Dirs[0].Path != c.list || b.Changes != nil || b.Trees != nil {
			t.Errorf("%s: got %+v, want %s", c.path, b, c.list)
		}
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
