package watcher

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GuHuiX0/everything/internal/fspath"
)

const (
	quiet   = 250 * time.Millisecond
	maxWait = 2 * time.Second
)

func start(t *testing.T, opt Options) *Watcher {
	t.Helper()
	opt.Quiet, opt.MaxWait = quiet, maxWait
	opt.Log = slog.New(slog.NewTextHandler(t.Output(), nil))
	if opt.MaxWatches == 0 {
		opt.MaxWatches = 1000
	}
	w, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func path(parts ...string) string { return string(fspath.Sep) + filepath.Join(parts...) }

// TestBatches feeds notifications in by hand and checks when and how they come
// out. The clock is simulated, so the times are exact.
func TestBatches(t *testing.T) {
	root, other := path("r"), path("other")
	run := func(name string, fn func(t *testing.T, w *Watcher)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := start(t, Options{Mode: "off", Roots: []string{root, other}})
				defer w.Close()
				fn(t, w)
			})
		})
	}
	receive := func(t *testing.T, w *Watcher, after time.Duration) Batch {
		t.Helper()
		begin := time.Now()
		b := <-w.Batches()
		if d := time.Since(begin); d != after {
			t.Errorf("batch arrived after %v, want %v", d, after)
		}
		slices.SortFunc(b.Changes, func(a, b Change) int { return strings.Compare(a.Path, b.Path) })
		return b
	}
	nothing := func(t *testing.T, w *Watcher) {
		t.Helper()
		select {
		case b := <-w.Batches():
			t.Errorf("unexpected batch %+v", b)
		case <-time.After(time.Hour):
		}
	}

	run("merges", func(t *testing.T, w *Watcher) {
		for range 10 {
			w.changed(root, path("r", "a"), false)
		}
		w.changed(root, path("r", "b"), true)
		w.changed(root, path("r", "b"), false) // still counts as created
		b := receive(t, w, quiet)
		if want := []Change{{path("r", "a"), false}, {path("r", "b"), true}}; !slices.Equal(b.Changes, want) || b.Dirs != nil || b.Trees != nil {
			t.Errorf("got %+v", b)
		}
		nothing(t, w)
	})
	run("waits for quiet", func(t *testing.T, w *Watcher) {
		go func() {
			for i := range 5 {
				w.changed(root, path("r", fmt.Sprint(i)), false)
				time.Sleep(quiet - time.Millisecond)
			}
		}()
		if b := receive(t, w, 4*(quiet-time.Millisecond)+quiet); len(b.Changes) != 5 {
			t.Errorf("got %+v", b)
		}
	})
	run("but not forever", func(t *testing.T, w *Watcher) {
		stop := make(chan struct{})
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(70 * time.Millisecond):
					w.changed(root, path("r", "log"), false)
				}
			}
		}()
		receive(t, w, 70*time.Millisecond+maxWait) // at 2070 ms
		receive(t, w, 30*time.Millisecond+maxWait) // the next change is at 2100 ms
		close(stop)
	})
	run("collects while the receiver is busy", func(t *testing.T, w *Watcher) {
		w.changed(root, path("r", "first"), false)
		time.Sleep(time.Minute)
		for i := range 20 {
			w.changed(root, path("r", fmt.Sprint(i)), false)
			time.Sleep(time.Second)
		}
		if b := receive(t, w, 0); len(b.Changes) != 1 {
			t.Errorf("got %+v", b)
		}
		if b := receive(t, w, 0); len(b.Changes) != 20 {
			t.Errorf("got %+v", b)
		}
		nothing(t, w)
	})
	run("lists busy directories", func(t *testing.T, w *Watcher) {
		for i := range maxNames + 10 {
			w.changed(root, path("r", "busy", fmt.Sprint(i)), i%2 == 0)
		}
		w.changed(root, path("r", "calm", "x"), false)
		b := receive(t, w, quiet)
		if len(b.Dirs) != 1 || b.Dirs[0].Path != path("r", "busy") || !slices.Equal(b.Changes, []Change{{path("r", "calm", "x"), false}}) || b.Trees != nil {
			t.Fatalf("got %+v", b)
		}
		for i := range maxNames + 10 {
			if b.Dirs[0].Created[fmt.Sprint(i)] != (i%2 == 0) {
				t.Errorf("%d: created is %v", i, i%2 != 0)
			}
		}
	})
	run("gives up on too many directories", func(t *testing.T, w *Watcher) {
		w.changed(other, path("other", "x"), false)
		for i := range maxDirs + 1 {
			w.changed(root, path("r", fmt.Sprint(i), "x"), false)
		}
		w.changed(root, path("r", "late", "x"), false)
		b := receive(t, w, quiet)
		want := []Change{{path("other", "x"), false}, {path("r", "late", "x"), false}}
		if !slices.Equal(b.Trees, []string{root}) || !slices.Equal(b.Changes, want) || b.Dirs != nil {
			t.Errorf("got %d changes, %d dirs, trees %v", len(b.Changes), len(b.Dirs), b.Trees)
		}
	})
	run("lost notifications", func(t *testing.T, w *Watcher) {
		w.changed(root, path("r", "a"), false)
		w.lost(root)
		b := receive(t, w, quiet)
		if !slices.Equal(b.Trees, []string{root}) || len(b.Changes) != 1 {
			t.Errorf("got %+v", b)
		}
	})
}

// modes are the real sources of this system.
func modes() []string {
	if runtime.GOOS == "windows" {
		return []string{"recursive", "fsnotify"}
	}
	return []string{"fsnotify"}
}

func TestModes(t *testing.T) {
	for mode, want := range map[string]string{"auto": modes()[0], "fsnotify": "fsnotify", "off": "off"} {
		w := start(t, Options{Mode: mode})
		if w.Mode() != want {
			t.Errorf("%q resolves to %q, want %q", mode, w.Mode(), want)
		}
		w.Close()
	}
	if runtime.GOOS != "windows" {
		if _, err := New(Options{Mode: "recursive"}); err == nil {
			t.Error("recursive mode should not be available")
		}
	}
	if _, err := New(Options{Mode: "x"}); err == nil {
		t.Error("unknown mode accepted")
	}
}

// expect waits until every change in want was reported and returns the trees
// that were reported as dirty meanwhile. The prefix "+" means as created. A
// change is also covered if its directory is to be listed.
func expect(t *testing.T, w *Watcher, what string, want ...string) (trees []string) {
	t.Helper()
	var seen []string
	timeout := time.After(10 * time.Second)
	for len(want) > 0 {
		select {
		case b := <-w.Batches():
			seen = append(seen, fmt.Sprintf("%+v", b))
			trees = append(trees, b.Trees...)
			want = slices.DeleteFunc(want, func(s string) bool {
				p, created := strings.CutPrefix(s, "+")
				return slices.ContainsFunc(b.Changes, func(c Change) bool { return c.Path == p && (c.Created || !created) }) ||
					slices.ContainsFunc(b.Dirs, func(d Dir) bool { return d.Path == filepath.Dir(p) })
			})
		case <-timeout:
			t.Fatalf("%s: not reported: %q\nseen:\n%s", what, want, strings.Join(seen, "\n"))
		}
	}
	return trees
}

func write(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func check(t *testing.T, errs ...error) {
	t.Helper()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestSources(t *testing.T) {
	for _, mode := range modes() {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			w := start(t, Options{
				Mode: mode, Roots: []string{root},
				Ignore: func(r, p string) bool {
					if r != root {
						t.Errorf("ignore called with root %q", r)
					}
					return strings.Contains(p, "ignored")
				},
			})
			defer w.Close()
			in := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }

			check(t, w.AddRoot(root), w.AddRoot(root), w.AddDir(root))
			write(t, in("ignored"))
			write(t, in("a.txt"))
			expect(t, w, "create", "+"+in("a.txt"))
			write(t, in("a.txt"))
			expect(t, w, "write", in("a.txt"))

			check(t, os.Mkdir(in("sub"), 0o700))
			expect(t, w, "mkdir", "+"+in("sub"))
			check(t, w.AddDir(in("sub")))
			write(t, in("sub", "äöü €.txt"))
			expect(t, w, "create below", "+"+in("sub", "äöü €.txt"))

			check(t, os.Rename(in("a.txt"), in("sub", "b.txt")))
			expect(t, w, "move", in("a.txt"), "+"+in("sub", "b.txt"))
			check(t, os.Remove(in("sub", "b.txt")))
			expect(t, w, "delete", in("sub", "b.txt"))

			check(t, os.Rename(in("sub"), in("moved")))
			expect(t, w, "rename directory", in("sub"), "+"+in("moved"))
			w.RemoveDirs([]string{in("sub")})
			check(t, w.AddDir(in("moved")))
			write(t, in("moved", "c.txt"))
			if underWine() && mode == "recursive" {
				expect(t, w, "create in renamed directory", "+"+in("sub", "c.txt")) // Wine keeps the old name
			} else {
				expect(t, w, "create in renamed directory", "+"+in("moved", "c.txt"))
			}
			check(t, os.RemoveAll(in("moved")))
			expect(t, w, "delete directory", in("moved"))

			// The whole root disappears and comes back.
			check(t, os.RemoveAll(root))
			w.RemoveRoot(root)
			w.RemoveRoot(root)
			if n := w.Watched(); n != 0 {
				t.Errorf("%d directories still being watched", n)
			}
			check(t, os.Mkdir(root, 0o700), w.AddRoot(root), w.AddDir(root))
			write(t, in("again"))
			expect(t, w, "create after coming back", "+"+in("again"))
		})
	}
}

func waitTree(t *testing.T, w *Watcher, root string) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case b := <-w.Batches():
			if slices.Contains(b.Trees, root) {
				return
			}
		case <-timeout:
			t.Fatal("root was not reported as dirty")
		}
	}
}

// TestOverflow makes the kernel drop notifications by not reading them for a
// while.
func TestOverflow(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the size of the queue is only known on Linux")
	}
	root := t.TempDir()
	var once sync.Once
	resume := make(chan struct{})
	w := start(t, Options{Mode: "fsnotify", Roots: []string{root}, Ignore: func(_, _ string) bool {
		once.Do(func() { <-resume })
		return false
	}})
	defer w.Close()
	check(t, w.AddRoot(root), w.AddDir(root))
	for i := range 12_000 { // creating and removing is at least two events, the limit is 16384 by default
		name := filepath.Join(root, fmt.Sprint(i))
		write(t, name)
		check(t, os.Remove(name))
	}
	close(resume)
	waitTree(t, w, root)
	write(t, filepath.Join(root, "after"))
	expect(t, w, "create after overflow", filepath.Join(root, "after"))
}

func TestMaxWatches(t *testing.T) {
	root := t.TempDir()
	w := start(t, Options{Mode: "fsnotify", Roots: []string{root}, MaxWatches: 2})
	defer w.Close()
	if err := w.AddDir(root); err == nil {
		t.Error("watching a directory of an unknown root should fail")
	}
	check(t, w.AddRoot(root), w.AddDir(root))
	for i, want := range []bool{true, false} {
		dir := filepath.Join(root, fmt.Sprint(i))
		check(t, os.Mkdir(dir, 0o700))
		if err := w.AddDir(dir); (err == nil) != want {
			t.Errorf("directory %d: %v", i, err)
		}
	}
	check(t, w.AddDir(root)) // known already, does not count again
	if w.Watched() != 2 {
		t.Errorf("%d directories watched, want 2", w.Watched())
	}
	w.RemoveDirs([]string{filepath.Join(root, "0")})
	check(t, w.AddDir(filepath.Join(root, "1")))
}

// TestStop removes roots and closes watchers in the middle of a stream of
// changes while directories are being added.
func TestStop(t *testing.T) {
	for _, mode := range modes() {
		root := t.TempDir()
		forever := func(wg *sync.WaitGroup, stop chan struct{}, fn func(i int)) {
			wg.Go(func() {
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
						fn(i)
					}
				}
			})
		}
		var writers sync.WaitGroup
		stopWriting := make(chan struct{})
		forever(&writers, stopWriting, func(i int) {
			// Fails if somebody closes a handle that is not theirs.
			if err := os.WriteFile(filepath.Join(root, fmt.Sprint(i%100)), []byte("x"), 0o600); err != nil {
				t.Error(err)
			}
		})
		for i := range 40 {
			w := start(t, Options{Mode: mode, Roots: []string{root}})
			check(t, w.AddRoot(root))
			var adders sync.WaitGroup
			stopAdding := make(chan struct{})
			for range 3 {
				forever(&adders, stopAdding, func(int) {
					w.AddDir(root)
					w.RemoveDirs([]string{root})
				})
			}
			time.Sleep(time.Duration(i%5) * time.Millisecond)
			if i%2 == 0 {
				w.RemoveRoot(root)
				check(t, w.AddRoot(root))
				w.RemoveRoot(root)
			}
			w.Close()
			close(stopAdding)
			adders.Wait()
			if n := w.Watched(); n != 0 {
				t.Errorf("%d directories still being watched", n)
			}
		}
		close(stopWriting)
		writers.Wait()
	}
}
