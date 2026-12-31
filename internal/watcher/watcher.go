// Package watcher notices changes below a set of root directories and reports
// them in debounced batches.
//
// A batch says where to look, not what happened. Notifications arrive late, out
// of order and sometimes not at all, so the receiver always reads the file
// system again and never trusts the event itself.
//
// There are two sources of notifications:
//
//   - "fsnotify" watches individual directories. Each one has to be registered,
//     including those created later, and it has to happen before the directory
//     is listed so that nothing falls between the two (AddDir).
//   - "recursive" uses the ability of ReadDirectoryChangesW to report a whole
//     tree. It exists on Windows only and is the default there.
//
// The reason for not using fsnotify on Windows by default is that it keeps an
// open handle on every directory it watches, and Windows refuses to rename or
// delete a directory while there is an open handle anywhere below it. Users of
// a file search tool must not find that they cannot rename their folders any
// more, or be asked for administrator rights to do so. The handles and the
// buffers that belong to them also limit the number of directories, and version
// 1.9.0 has bugs that make a new scan of the root necessary whenever a directory
// is renamed (see fsnotifyFixes). A recursive watch needs a single handle for
// each root.
package watcher

import (
	"fmt"
	"log/slog"
	"maps"
	"runtime"
	"sync"
	"time"

	"github.com/GuHuiX0/everything/internal/fspath"
)

// Change is a file or directory that should be looked at.
type Change struct {
	Path string
	// Created is set if something appeared under this name, whether it is new,
	// was moved there or replaced something else. A directory then has to be
	// scanned completely.
	Created bool
}

// Batch is what has changed since the previous one.
type Batch struct {
	// Changes are single files and directories.
	Changes []Change
	// Dirs are directories with so many changes that listing them again is
	// cheaper than looking at each file.
	Dirs []Dir
	// Trees are dirty: notifications were lost, so anything below them may
	// have changed.
	Trees []string
}

// Dir is a directory to list again.
type Dir struct {
	Path string
	// Created has the names for which Change.Created would be set.
	Created map[string]bool
}

// Options configure a Watcher.
type Options struct {
	Mode       string // "auto", "recursive", "fsnotify" or "off"
	Roots      []string
	MaxWatches int // directories fsnotify may watch

	// Ignore is asked about every notification, before anything is stored. It
	// must be fast.
	Ignore func(root, path string) bool

	// A batch is sent when nothing has happened for Quiet, or when its oldest
	// change is MaxWait old, whichever comes first.
	Quiet, MaxWait time.Duration

	Log *slog.Logger
}

const (
	// maxNames is the number of changes in one directory after which it is
	// listed as a whole. A listing costs about as much as looking at a handful
	// of files, but directories can be very large.
	maxNames = 32

	// maxDirs is the number of directories with changes after which the whole
	// root is declared dirty. This limits memory, nothing else.
	maxDirs = 50_000
)

// Watcher is safe for concurrent use.
type Watcher struct {
	opt     Options
	mode    string
	src     source
	batches chan Batch
	stop    chan struct{}
	wg      sync.WaitGroup
	pending pending
}

// source turns kernel notifications into calls of changed and lost.
type source interface {
	// addRoot starts watching a root, unless it is being watched already.
	addRoot(root string) error
	// removeRoot stops watching a root and everything below it.
	removeRoot(root string)
	// addDir and removeDir are for sources that watch single directories.
	addDir(root, dir string) error
	removeDir(root, dir string)
	// watched is the number of directories being watched.
	watched() int
	close()
}

// New creates a Watcher. It reports nothing until AddRoot is called.
func New(opt Options) (*Watcher, error) {
	w := &Watcher{opt: opt, mode: opt.Mode, batches: make(chan Batch), stop: make(chan struct{})}
	w.pending.wake = make(chan struct{}, 1)
	w.pending.roots = map[string]*pendingRoot{}
	if w.mode == "auto" {
		w.mode = "fsnotify"
		if runtime.GOOS == "windows" {
			w.mode = "recursive"
		}
	}
	switch w.mode {
	case "fsnotify":
		w.src = newFSNotify(w)
	case "recursive":
		if w.src = newRecursive(w); w.src == nil {
			return nil, fmt.Errorf("recursive watching is not available on %s", runtime.GOOS)
		}
	case "off":
		w.src = off{}
	default:
		return nil, fmt.Errorf("unknown watch mode %q", opt.Mode)
	}
	w.wg.Go(w.run)
	return w, nil
}

// off is the source that never reports anything.
type off struct{}

func (off) addRoot(string) error        { return nil }
func (off) removeRoot(string)           {}
func (off) addDir(string, string) error { return nil }
func (off) removeDir(string, string)    {}
func (off) watched() int                { return 0 }
func (off) close()                      {}

// Mode returns the source in use, with "auto" resolved.
func (w *Watcher) Mode() string { return w.mode }

// Watched returns the number of directories being watched. In recursive mode
// these are the roots.
func (w *Watcher) Watched() int { return w.src.watched() }

// Batches is the channel on which changes are delivered. While the receiver is
// busy, further changes are merged into the next batch.
func (w *Watcher) Batches() <-chan Batch { return w.batches }

// AddRoot starts watching a root. It does nothing if the root is being watched
// already, and starts again if the watch is broken.
func (w *Watcher) AddRoot(root string) error { return w.src.addRoot(root) }

// RemoveRoot stops watching a root. A watch belongs to a directory, not to its
// path, so this is needed when the directory was replaced by another one.
func (w *Watcher) RemoveRoot(root string) { w.src.removeRoot(root) }

// AddDir watches a directory below a root. Call it before listing the directory:
// then every change is either in the listing or reported.
func (w *Watcher) AddDir(dir string) error { return w.src.addDir(w.rootOf(dir), dir) }

// RemoveDirs stops watching directories. This is necessary for those that were
// moved: the kernel keeps watching them, and changes would still be reported
// under the old path.
func (w *Watcher) RemoveDirs(dirs []string) {
	for _, d := range dirs {
		w.src.removeDir(w.rootOf(d), d)
	}
}

func (w *Watcher) rootOf(path string) string {
	for _, r := range w.opt.Roots {
		if _, ok := fspath.Rel(r, path); ok {
			return r
		}
	}
	return ""
}

// Close stops watching. Batches is not closed.
func (w *Watcher) Close() {
	close(w.stop)
	w.src.close()
	w.wg.Wait()
}

// changed is called by the source for each notification. It must not block, or
// notifications would be lost in the kernel.
func (w *Watcher) changed(root, path string, created bool) {
	if long, ok := longName(path); ok {
		if !w.ignored(root, long) {
			dir, name := fspath.Split(long)
			w.pending.add(root, dir, name, created)
		}
		return
	}
	// A short name (PROGRA~1) of something that does not exist any more. List
	// the closest directory whose real name can still be found out.
	for dir, _ := fspath.Split(path); ; dir, _ = fspath.Split(dir) {
		if _, inside := fspath.Rel(root, dir); !inside {
			return // the root itself is gone
		}
		if long, ok := longName(dir); ok {
			if !w.ignored(root, long) {
				w.pending.add(root, long, "", false)
			}
			return
		}
	}
}

func (w *Watcher) ignored(root, path string) bool {
	return w.opt.Ignore != nil && w.opt.Ignore(root, path)
}

// lost is called by the source when notifications may have been dropped.
func (w *Watcher) lost(root string) { w.pending.lost(root) }

func (w *Watcher) run() {
	for {
		select {
		case <-w.pending.wake:
		case <-w.stop:
			return
		}
		for {
			wait := w.pending.due(w.opt.Quiet, w.opt.MaxWait)
			if wait <= 0 {
				break
			}
			select {
			case <-time.After(wait):
			case <-w.stop:
				return
			}
		}
		select {
		case w.batches <- w.pending.take():
		case <-w.stop:
			return
		}
	}
}

// pending merges changes until they are due. However often a file is written, it
// is one entry; and a directory with many changes is a single entry, too.
type pending struct {
	mu    sync.Mutex
	roots map[string]*pendingRoot
	first time.Time     // when the oldest change arrived, zero if there is none
	last  time.Time     // when the newest did
	wake  chan struct{} // receives when the first change arrives
}

type pendingRoot struct {
	dirty bool // notifications were lost
	dirs  map[string]*pendingDir
}

// pendingDir has the names that changed in a directory and whether they were
// created. If there are too many only the created ones are kept.
type pendingDir struct {
	all   bool // list the directory
	names map[string]bool
}

// arrived notes the time of a change and returns the entry for its root.
func (p *pending) arrived(root string) *pendingRoot {
	p.last = time.Now()
	if p.first.IsZero() {
		p.first = p.last
		select {
		case p.wake <- struct{}{}:
		default:
		}
	}
	r := p.roots[root]
	if r == nil {
		r = &pendingRoot{dirs: map[string]*pendingDir{}}
		p.roots[root] = r
	}
	return r
}

// add records a change of name in dir, or of an unknown one if name is empty.
func (p *pending) add(root, dir, name string, created bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.arrived(root)
	d := r.dirs[dir]
	if d == nil {
		if len(r.dirs) >= maxDirs {
			clear(r.dirs)
			r.dirty = true
			return
		}
		d = &pendingDir{names: map[string]bool{}}
		r.dirs[dir] = d
	}
	if name != "" && (created || !d.all) {
		d.names[name] = d.names[name] || created
	}
	if !d.all && (name == "" || len(d.names) > maxNames) {
		d.all = true
		maps.DeleteFunc(d.names, func(_ string, created bool) bool { return !created })
	}
}

func (p *pending) lost(root string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.arrived(root).dirty = true
}

// due returns how long to wait before the changes should be sent.
func (p *pending) due(quiet, maxWait time.Duration) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return min(time.Until(p.last.Add(quiet)), time.Until(p.first.Add(maxWait)))
}

// take returns the changes and forgets about them.
func (p *pending) take() (b Batch) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for root, r := range p.roots {
		if r.dirty {
			b.Trees = append(b.Trees, root)
		}
		for path, d := range r.dirs {
			if d.all {
				b.Dirs = append(b.Dirs, Dir{path, d.names})
				continue
			}
			for name, created := range d.names {
				b.Changes = append(b.Changes, Change{fspath.Join(path, name), created})
			}
		}
	}
	p.roots = map[string]*pendingRoot{}
	p.first, p.last = time.Time{}, time.Time{}
	return b
}
