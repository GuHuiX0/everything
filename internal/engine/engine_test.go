package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GuHuiX0/everything/internal/config"
	"github.com/GuHuiX0/everything/internal/index"
	"github.com/GuHuiX0/everything/internal/search"
	"github.com/GuHuiX0/everything/internal/watcher"
)

func init() {
	checkInterval = 50 * time.Millisecond
	minRest = 10 * time.Millisecond
}

// modes are the ways to follow changes on this system.
func modes() []string {
	if runtime.GOOS == "windows" {
		return []string{"recursive", "fsnotify"}
	}
	return []string{"fsnotify"}
}

// setup returns settings with one empty root. There are no periodic scans, so
// that nothing hides a missed notification.
func setup(t *testing.T) (cfg config.Config, root string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "root")
	must(t, os.Mkdir(root, 0o700))
	cfg = config.Default()
	cfg.Roots = []string{root}
	cfg.Ignore = []string{"ignored/", "*.tmp"}
	cfg.RescanInterval = 0
	cfg.SaveInterval = config.Duration(100 * time.Millisecond)
	cfg.DataDir = filepath.Join(base, "data")
	must(t, cfg.Resolve())
	return cfg, cfg.Roots[0] // without short names, which TEMP can contain on Windows
}

func run(t *testing.T, cfg config.Config) *Engine {
	t.Helper()
	e, err := Start(cfg, slog.New(slog.NewTextHandler(t.Output(), nil)))
	must(t, err)
	return e
}

func waitReady(t *testing.T, e *Engine) {
	t.Helper()
	select {
	case <-e.Ready():
	case <-time.After(20 * time.Second):
		t.Fatal("the first scan does not end")
	}
}

func must(t testing.TB, errs ...error) {
	t.Helper()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func write(t *testing.T, content string, path ...string) {
	t.Helper()
	p := filepath.Join(path...)
	must(t, os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte(content), 0o600))
}

// state is what is known about every path.
type state map[string]index.Entry

// onDisk reads everything the simple way.
func onDisk(t *testing.T, cfg config.Config) state {
	t.Helper()
	s := state{}
	for _, root := range cfg.Roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if gone(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if d.Name() == "ignored" && d.IsDir() {
				return fs.SkipDir
			}
			if strings.HasSuffix(d.Name(), ".tmp") || d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			fi, err := os.Lstat(path)
			if gone(err) {
				return nil
			}
			if err != nil {
				return err
			}
			e := index.Entry{Name: d.Name(), MTime: fi.ModTime().UnixNano(), IsDir: d.IsDir()}
			if !e.IsDir {
				e.Size = fi.Size()
			}
			s[path] = e
			return nil
		})
		must(t, err)
	}
	return s
}

func indexed(t *testing.T, x *index.Index) state {
	t.Helper()
	s := state{}
	x.View(func(v index.View) {
		for id := index.ID(1); int(id) < v.Len(); id++ {
			if !v.Live(id) {
				continue
			}
			path := string(v.AppendPath(nil, id))
			if _, dup := s[path]; dup {
				t.Errorf("%s is in the index twice", path)
			}
			s[path] = index.Entry{Name: string(v.Name(id)), Size: v.Size(id), MTime: v.MTime(id), IsDir: v.IsDir(id)}
		}
	})
	return s
}

func diff(want, got state) (lines []string) {
	for path, w := range want {
		g, ok := got[path]
		if w.IsDir && runtime.GOOS == "windows" {
			w.MTime, g.MTime = 0, 0 // NTFS updates it in listings when it likes
		}
		if !ok {
			lines = append(lines, "missing "+path)
		} else if g != w {
			lines = append(lines, fmt.Sprintf("%s is %+v, want %+v", path, g, w))
		}
	}
	for path := range got {
		if _, ok := want[path]; !ok {
			lines = append(lines, "not on disk "+path)
		}
	}
	slices.Sort(lines)
	return lines
}

// settle waits until the index agrees with the disk.
func settle(t *testing.T, e *Engine, what string) {
	t.Helper()
	var d []string
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		// Read the disk every time: on Windows a deleted directory can stay
		// around until fsnotify lets go of it.
		if d = diff(onDisk(t, e.cfg), indexed(t, e.index)); d == nil {
			return
		}
	}
	t.Fatalf("%s: index and disk differ:\n%s", what, strings.Join(d[:min(len(d), 20)], "\n"))
}

func found(t *testing.T, e *Engine, query string) (names []string) {
	t.Helper()
	res, err := e.Search(t.Context(), query, search.Options{NoFuzzy: true})
	must(t, err)
	for _, h := range res.Hits {
		names = append(names, h.Name)
	}
	slices.Sort(names)
	return names
}

func TestRestart(t *testing.T) {
	cfg, root := setup(t)
	write(t, "1", root, "keep", "report.txt")
	write(t, "1", root, "change", "report.md")
	write(t, "1", root, "delete", "sub", "report.doc")
	write(t, "1", root, "ignored", "report.x")
	write(t, "1", root, "report.tmp")
	e := run(t, cfg)
	waitReady(t, e)
	settle(t, e, "first start")
	must(t, e.Close())

	write(t, "longer", root, "change", "report.md")
	write(t, "1", root, "new", "deep", "report.new")
	must(t, os.RemoveAll(filepath.Join(root, "delete")))

	// What was known before must be there at once, however slow the disk is.
	x, when, err := Snapshot(t.Context(), cfg)
	must(t, err)
	if when.IsZero() || time.Since(when) > time.Minute {
		t.Errorf("snapshot is from %v", when)
	}
	if n := x.Stats(); n.Files != 3 {
		t.Errorf("%d files in the snapshot, want 3", n.Files)
	}
	e = run(t, cfg)
	if s, _ := e.Status(t.Context()); s.Files < 3 || s.Current.Before(when) {
		t.Errorf("right after the start: %+v, snapshot is from %v", s, when)
	}
	waitReady(t, e)
	settle(t, e, "after a restart")
	if got := found(t, e, "report"); !slices.Equal(got, []string{"report.md", "report.new", "report.txt"}) {
		t.Errorf("found %q", got)
	}
	must(t, e.Close())

	// Other settings: the snapshot is still useful, but it is not complete.
	cfg.Ignore = nil
	if _, when, err = Snapshot(t.Context(), cfg); err != nil || !when.IsZero() {
		t.Errorf("snapshot with other settings: %v, %v", when, err)
	}
	e = run(t, cfg)
	if s, _ := e.Status(t.Context()); !s.Current.IsZero() && s.Roots[0].Scanned.IsZero() {
		t.Errorf("claims to be complete before the scan is over: %+v", s)
	}
	waitReady(t, e)
	if s, _ := e.Status(t.Context()); s.Current.IsZero() || s.Files != 5 {
		t.Errorf("after the scan: %+v", s)
	}
	must(t, e.Close())

	// Stopped again before there was time for a scan.
	for i := range 20 {
		cfg.Ignore = []string{fmt.Sprint("nothing", i)}
		e = run(t, cfg)
		must(t, e.Close())
		_, when, err := Snapshot(t.Context(), cfg)
		must(t, err)
		if s := e.roots[0].get(); !when.IsZero() && s.Scanned.IsZero() {
			t.Fatalf("snapshot is from %v without a scan: %+v", when, s)
		}
	}
}

// TestFollow checks each kind of change on its own.
func TestFollow(t *testing.T) {
	for _, mode := range modes() {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			cfg, root := setup(t)
			cfg.Watch = mode
			in := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
			for i := range 5 {
				write(t, "x", root, "a", fmt.Sprint(i), "f")
			}
			e := run(t, cfg)
			defer e.Close()
			waitReady(t, e)

			write(t, "1", root, "file")
			settle(t, e, "create")
			write(t, "22", root, "file")
			settle(t, e, "modify")
			must(t, os.Rename(in("file"), in("a", "1", "file2")))
			settle(t, e, "move file")
			must(t, os.Remove(in("a", "1", "file2")))
			settle(t, e, "delete")
			write(t, "x", root, "b", "c", "d", "e")
			settle(t, e, "create nested directories")
			write(t, "x", root, "b", "c", "d", "e2")
			settle(t, e, "create in a new directory")
			write(t, "x", root, "b", "ignored", "e")
			write(t, "x", root, "b", "x.tmp")
			write(t, "x", root, "b", "f") // the time of b itself is only updated along with something visible
			settle(t, e, "create ignored files")
			for i := range 200 {
				write(t, "x", root, "busy", fmt.Sprint(i))
				write(t, "x", root, "busy", fmt.Sprint("dir", i), "f")
			}
			settle(t, e, "many changes")
			must(t, os.RemoveAll(in("busy")))
			settle(t, e, "delete a directory")
			must(t, os.RemoveAll(in("a", "2")))
			write(t, "y", root, "a", "2", "other")
			settle(t, e, "replace a directory")
			must(t, os.RemoveAll(in("a", "3")))
			write(t, "y", root, "a", "3")
			settle(t, e, "replace a directory with a file")
			must(t, os.Remove(in("a", "3")))
			write(t, "y", root, "a", "3", "f", "f")
			settle(t, e, "replace a file with a directory")
			must(t, os.Rename(in("a", "3"), in("a", "3x")))
			write(t, "y", root, "a", "3", "f")
			settle(t, e, "rename a directory and use its name again")
			must(t, os.Rename(in("b"), in("B")))
			settle(t, e, "change the case of a directory")

			if runtime.GOOS != "windows" {
				outside := t.TempDir()
				write(t, "x", outside, "secret")
				must(t, os.Symlink(outside, in("link")), os.Symlink(root, in("a", "loop")))
				write(t, "x", root, "after")
				settle(t, e, "links")
				must(t, os.Remove(in("link")), os.Rename(outside, in("link")))
				settle(t, e, "replace a link with a directory")
			}
			scans(t, e, mode, 1)
		})
	}
}

// scans checks that the root was not scanned more often than expected, i.e. that
// it was really notifications that kept the index up to date.
func scans(t *testing.T, e *Engine, mode string, want int64) {
	t.Helper()
	if mode == "fsnotify" && runtime.GOOS == "windows" {
		return // needs them, see watcher.fsnotifyFixes
	}
	if n := e.roots[0].scans.Load(); n != want {
		t.Errorf("the root was scanned %d times, want %d", n, want)
	}
}

// TestFollowRenamed makes changes in directories after they were moved.
func TestFollowRenamed(t *testing.T) {
	for _, mode := range modes() {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			if mode == "recursive" && underWine() {
				t.Skip("Wine reports the wrong path")
			}
			cfg, root := setup(t)
			cfg.Watch = mode
			cfg.Workers = 1 // makes the order of scans predictable
			in := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
			write(t, "x", root, "a", "b", "c", "f")
			write(t, "x", root, "ab", "f")
			write(t, "x", root, "other", "f")
			e := run(t, cfg)
			defer e.Close()
			waitReady(t, e)

			must(t, os.Rename(in("a"), in("new")))
			settle(t, e, "rename")
			for _, dir := range []string{in("new"), in("new", "b"), in("new", "b", "c"), in("ab")} {
				write(t, "x", dir, "g")
				settle(t, e, "create in "+dir)
			}
			must(t, os.Rename(in("new"), in("other", "moved")))
			settle(t, e, "move")
			write(t, "x", root, "other", "moved", "b", "c", "h")
			settle(t, e, "create in moved directory")
			for i := range 100 { // the directory is listed instead of looking at each name
				write(t, "x", root, "other", fmt.Sprint(i))
			}
			must(t, os.Rename(in("other", "moved"), in("other", "again")))
			settle(t, e, "rename in a busy directory")
			write(t, "x", root, "other", "again", "b", "c", "i")
			settle(t, e, "create after that")

			// The new place is scanned first, being the first in the alphabet.
			must(t, os.Rename(in("other", "again"), in("again")))
			write(t, "x", root, "other", "again", "f")
			settle(t, e, "move a directory and use its name again")
			for _, dir := range []string{in("again", "b"), in("again", "b", "c"), in("other", "again")} {
				write(t, "x", dir, "j")
				settle(t, e, "create in "+dir)
			}
			scans(t, e, mode, 1)
		})
	}
}

// TestRandom does random things and checks that the index can keep up.
func TestRandom(t *testing.T) {
	for _, mode := range modes() {
		for _, renames := range []bool{false, true} {
			if renames && mode == "recursive" && underWine() {
				continue
			}
			t.Run(fmt.Sprintf("%s/renames=%v", mode, renames), func(t *testing.T) {
				t.Parallel()
				seed := uint64(time.Now().UnixNano())
				t.Log("seed", seed)
				cfg, root := setup(t)
				cfg.Watch = mode
				e := run(t, cfg)
				defer func() { must(t, e.Close()) }()
				m := mess{rng: rand.New(rand.NewPCG(seed, 0)), root: root, renames: renames}
				for round := range 12 {
					for range 60 {
						m.step()
					}
					settle(t, e, fmt.Sprintf("round %d", round))
				}
				if m.done < 400 {
					t.Errorf("only %d operations succeeded", m.done)
				}
				scans(t, e, mode, 1)

				// What was saved has to be the same as well.
				must(t, e.Close())
				x, _, err := Snapshot(t.Context(), cfg)
				must(t, err)
				if d := diff(indexed(t, e.index), indexed(t, x)); d != nil {
					t.Errorf("snapshot and index differ:\n%s", strings.Join(d[:min(len(d), 20)], "\n"))
				}
				e = run(t, cfg)
			})
		}
	}
}

// mess makes random changes. With so few names, most of them hit something that
// exists.
type mess struct {
	rng     *rand.Rand
	root    string
	renames bool // rename and move directories as well
	done    int
}

func (m *mess) path() string {
	p := m.root
	for range 1 + m.rng.IntN(4) {
		p = filepath.Join(p, []string{"a", "b", "ab", "abc", "A"}[m.rng.IntN(5)])
	}
	return p
}

func (m *mess) step() {
	p, q := m.path(), m.path()
	var err error
	switch m.rng.IntN(10) {
	case 0, 1, 2:
		err = os.WriteFile(filepath.Join(p, fmt.Sprint("f", m.rng.IntN(5))), make([]byte, m.rng.IntN(100)), 0o600)
	case 3, 4:
		err = os.MkdirAll(p, 0o700)
	case 5:
		err = os.Remove(p)
	case 6:
		if m.rng.IntN(3) == 0 {
			err = os.RemoveAll(p)
		}
	case 7:
		for i := range m.rng.IntN(60) {
			err = os.WriteFile(filepath.Join(p, fmt.Sprint("many", i)), nil, 0o600)
		}
	case 8:
		if fi, e := os.Lstat(p); e == nil && (m.renames || !fi.IsDir()) {
			err = os.Rename(p, q)
		}
	case 9:
		time.Sleep(time.Duration(m.rng.IntN(30)) * time.Millisecond)
	}
	if err == nil {
		m.done++
	}
}

// TestLostNotifications changes things without the engine being told, and then
// tells it that it may have missed something.
func TestLostNotifications(t *testing.T) {
	cfg, root := setup(t)
	cfg.Watch = "off"
	write(t, "x", root, "a", "b", "f")
	write(t, "x", root, "c", "f")
	e := run(t, cfg)
	defer e.Close()
	waitReady(t, e)
	settle(t, e, "start")
	write(t, "x", root, "a", "b", "g")
	must(t, os.RemoveAll(filepath.Join(root, "c")))
	time.Sleep(200 * time.Millisecond)
	if diff(onDisk(t, cfg), indexed(t, e.index)) == nil {
		t.Fatal("nothing should have been noticed yet")
	}
	e.apply(watcher.Batch{Trees: []string{root}})
	settle(t, e, "after losing notifications")
	if n := e.roots[0].scans.Load(); n != 2 {
		t.Errorf("scanned %d times, want 2", n)
	}
}

// TestApply hands over notifications directly, some of which are hard to provoke.
func TestApply(t *testing.T) {
	cfg, root := setup(t)
	cfg.Watch = "off"
	in := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	when := time.Unix(1_700_000_000, 0)
	write(t, "x", root, "swap", "sub", "old")
	write(t, "x", root, "gone", "f")
	must(t, os.Chtimes(in("swap", "sub"), when, when), os.Chtimes(in("swap"), when, when))
	e := run(t, cfg)
	defer e.Close()
	waitReady(t, e)

	write(t, "x", root, "a", "b", "c", "f")
	write(t, "x", root, "a", "g")
	e.apply(watcher.Batch{Changes: []watcher.Change{{Path: in("a", "b", "c", "f")}, {Path: root}}})
	settle(t, e, "change in a directory that is not in the index")

	for i := range 10 {
		write(t, "x", root, fmt.Sprint(i), "sub", "f")
	}
	e.apply(watcher.Batch{Dirs: []watcher.Dir{{Path: root}}})
	settle(t, e, "new directories in a busy directory")

	// Nothing but the name tells that this is another directory.
	write(t, "x", root, "a", "new", "sub", "new")
	must(t, os.Chtimes(in("a", "new", "sub"), when, when), os.Chtimes(in("a", "new"), when, when))
	must(t, os.RemoveAll(in("swap")), os.Rename(in("a", "new"), in("swap")))
	e.apply(watcher.Batch{Dirs: []watcher.Dir{{Path: root, Created: map[string]bool{"swap": true}}, {Path: in("a")}}})
	settle(t, e, "replaced directory in a busy directory")

	must(t, os.RemoveAll(in("gone")))
	if subdirs := e.visit(in("gone")); subdirs != nil {
		t.Errorf("got %q", subdirs)
	}
	settle(t, e, "directory disappears during a scan")
	must(t, os.RemoveAll(in("a")))
	e.apply(watcher.Batch{Dirs: []watcher.Dir{{Path: in("a")}, {Path: in("a", "b")}, {Path: filepath.Dir(root)}}})
	settle(t, e, "busy directory is gone")
}

// TestNoGap creates files while their directory is being read and starts to be
// watched. Each of them has to be either in the listing or reported.
func TestNoGap(t *testing.T) {
	cfg, root := setup(t)
	const n = 400
	dir := func(i int) string { return filepath.Join(root, fmt.Sprint(i)) }
	for i := range n {
		must(t, os.Mkdir(dir(i), 0o700))
	}
	e := run(t, cfg)
	defer e.Close()
	waitReady(t, e)
	for i := range n {
		e.watch.RemoveDirs([]string{dir(i)})
		done := make(chan struct{})
		go func() {
			defer close(done)
			for begin := time.Now(); time.Since(begin) < time.Duration(i/4)*time.Microsecond; {
			}
			os.WriteFile(filepath.Join(dir(i), "f"), nil, 0o600)
		}()
		e.syncDir(dir(i))
		<-done
	}
	settle(t, e, "files created during the scan")
	scans(t, e, "", 1)
}

func TestPeriodicScan(t *testing.T) {
	cfg, root := setup(t)
	cfg.Watch = "off"
	cfg.RescanInterval = config.Duration(300 * time.Millisecond)
	e := run(t, cfg)
	defer e.Close()
	waitReady(t, e)
	write(t, "x", root, "f")
	settle(t, e, "after a while")
}

// TestRootComesAndGoes is about drives that are connected and disconnected, and
// about directories that take the place of another one.
func TestRootComesAndGoes(t *testing.T) {
	for _, mode := range modes() {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			cfg, root := setup(t)
			cfg.Watch = mode
			away := root + "-away"
			write(t, "x", root, "a", "zebra")
			must(t, os.Rename(root, away))

			e := run(t, cfg)
			defer e.Close()
			waitReady(t, e) // there is nothing to wait for
			online := func(want bool) {
				t.Helper()
				for end := time.Now().Add(5 * time.Second); e.roots[0].get().Online != want; time.Sleep(5 * time.Millisecond) {
					if time.Now().After(end) {
						t.Fatalf("online is not %v", want)
					}
				}
			}
			online(false)
			must(t, os.Rename(away, root))
			settle(t, e, "appears")

			must(t, os.Rename(root, away))
			online(false)
			e.apply(watcher.Batch{Changes: []watcher.Change{{Path: filepath.Join(root, "a", "zebra")}, {Path: filepath.Join(root, "a"), Created: true}}})
			e.visit(filepath.Join(root, "a"))
			if got := found(t, e, "zebra"); !slices.Equal(got, []string{"zebra"}) {
				t.Errorf("files of a missing root should stay, got %q", got)
			}
			write(t, "x", away, "b", "g")
			must(t, os.Rename(away, root))
			settle(t, e, "comes back")
			write(t, "x", root, "b", "h")
			settle(t, e, "changes after that")

			// Another directory takes its place between two checks.
			write(t, "x", away, "c", "i")
			must(t, os.Rename(root, root+"-old"), os.Rename(away, root))
			settle(t, e, "replaced")
			write(t, "x", root, "c", "j")
			settle(t, e, "changes in the new one")
			write(t, "x", root+"-old", "b", "k")
			settle(t, e, "changes in the old one")
		})
	}
}

func TestOneInstance(t *testing.T) {
	cfg, _ := setup(t)
	if Running(cfg.DataDir) {
		t.Error("running before the start")
	}
	e := run(t, cfg)
	if _, err := Start(cfg, slog.New(slog.DiscardHandler)); !errors.Is(err, ErrInUse) {
		t.Errorf("second instance: %v", err)
	}
	if !Running(cfg.DataDir) {
		t.Error("not running after the start")
	}
	must(t, e.Close())

	// Asking must not get in the way of an instance that is starting.
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Microsecond):
				Running(cfg.DataDir)
			}
		}
	}()
	for range 20 {
		must(t, run(t, cfg).Close())
	}
	close(stop)
	<-stopped
	if Running(cfg.DataDir) {
		t.Error("running after the end")
	}
}

func TestDamagedSnapshot(t *testing.T) {
	cfg, root := setup(t)
	for i := range 2000 {
		write(t, "x", root, fmt.Sprint("a file with a rather long name to fill the database ", i))
	}
	e := run(t, cfg)
	waitReady(t, e)
	must(t, e.Close())
	path := databasePath(cfg)
	b, err := os.ReadFile(path)
	must(t, err)
	for i := len(b) / 2; i < len(b)/2+20_000; i++ {
		b[i] ^= 0xff
	}
	must(t, os.WriteFile(path, b, 0o600))
	// The first time, the damaged file cannot be moved out of the way.
	obstacle := path + ".damaged"
	must(t, os.Mkdir(obstacle, 0o700))
	e = run(t, cfg)
	waitReady(t, e)
	settle(t, e, "start with a damaged snapshot")
	saves := func(want bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			st, err := e.Status(t.Context())
			must(t, err)
			if (st.SaveError == "") == want {
				return
			}
			if time.Now().After(end) {
				t.Fatalf("saving works is not %v, error %q", want, st.SaveError)
			}
		}
	}
	saves(false)
	must(t, os.Remove(obstacle))
	saves(true)
	must(t, e.Close())

	e = run(t, cfg)
	st, err := e.Status(t.Context())
	must(t, err)
	if st.Files != 2000 || st.Current.IsZero() {
		t.Errorf("the new snapshot is not complete: %+v", st)
	}
	must(t, e.Close())
}

func TestNoAccess(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a user without special rights")
	}
	cfg, root := setup(t)
	write(t, "x", root, "private", "sub", "secret")
	write(t, "x", root, "public", "file")
	private := filepath.Join(root, "private")
	e := run(t, cfg)
	waitReady(t, e)
	must(t, e.Close())
	must(t, os.Chmod(private, 0))
	defer os.Chmod(private, 0o700)
	write(t, "x", root, "public", "file2")

	e = run(t, cfg)
	defer e.Close()
	waitReady(t, e)
	if got := found(t, e, "file"); len(got) != 2 {
		t.Errorf("found %q", got)
	}
	if got := found(t, e, "secret"); len(got) != 1 {
		t.Error("what cannot be read should stay as it was")
	}
	if s := e.roots[0].get(); s.Unreadable != 1 {
		t.Errorf("%d unreadable directories, want 1", s.Unreadable)
	}
	must(t, os.Chmod(private, 0o700))
	write(t, "x", root, "private", "sub", "secret2")
	e.roots[0].markDirty()
	settle(t, e, "next scan after access was granted again")
}
