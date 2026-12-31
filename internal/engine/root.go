package engine

import (
	"context"
	"io/fs"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GuHuiX0/everything/internal/index"
	"github.com/GuHuiX0/everything/internal/scanner"
)

// Variables so that tests need not wait.
var (
	// checkInterval is how often a root directory is looked at. There is no
	// notification when a drive is connected or when the root is renamed.
	checkInterval = 30 * time.Second

	// minRest is the shortest time between two scans of a root.
	minRest = time.Second
)

// root is a configured directory. Everything below it is scanned as a whole
// when it appears, when it is dirty, and once in a while to be safe.
type root struct {
	path  string
	dirty atomic.Bool   // notifications were lost: anything may have changed
	check chan struct{} // asks tend to look at the directory now

	unreadable, unwatched atomic.Int64 // directories, since the last scan began
	scans                 atomic.Int64 // finished so far

	mu     sync.Mutex
	status RootStatus
}

// RootStatus describes one root.
type RootStatus struct {
	Path     string `json:"path"`
	Online   bool   `json:"online"`   // the directory exists
	Scanning bool   `json:"scanning"` // it is being compared with the disk
	Watched  bool   `json:"watched"`  // changes are being followed
	checked  bool   // false until it is known whether the directory exists

	// Scanned is when the last complete scan began and Took how long it went on.
	Scanned time.Time     `json:"scanned,omitzero"`
	Took    time.Duration `json:"took_ns"`

	Unreadable int `json:"unreadable_dirs"` // access denied or some other error
	Unwatched  int `json:"unwatched_dirs"`  // only updated by scans
}

func (r *root) get() RootStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.status
	s.Unreadable, s.Unwatched = int(r.unreadable.Load()), int(r.unwatched.Load())
	return s
}

func (r *root) set(fn func(s *RootStatus)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(&r.status)
}

// poke makes tend look at the directory without delay.
func (r *root) poke() {
	select {
	case r.check <- struct{}{}:
	default:
	}
}

func (r *root) markDirty() {
	r.dirty.Store(true)
	r.poke()
}

// exists is asked before anything is deleted from the index, because everything
// seems to be gone when a drive is disconnected.
func (r *root) exists() bool {
	_, err := os.Stat(r.path)
	return err == nil
}

// tend looks after one root.
func (e *Engine) tend(ctx context.Context, r *root) {
	seen := sync.OnceFunc(e.unseen.Done)
	defer seen()
	var (
		known   fs.FileInfo // the directory that was scanned
		missing bool
		last    time.Time // when the last scan began
		rest    time.Time // no scan before
	)
	for {
		wait := checkInterval
		if fi, err := scanner.Identify(r.path); err != nil {
			if !missing {
				e.log.Warn("root directory is not available, keeping what is known about it", "root", r.path, "error", err)
			}
			known, missing = nil, true
			r.set(func(s *RootStatus) { s.Online, s.Watched, s.checked = false, false, true })
			seen()
		} else {
			e.index.Upsert(r.path, index.Entry{IsDir: true, MTime: fi.ModTime().UnixNano()})
			missing = false
			r.set(func(s *RootStatus) { s.Online, s.checked = true, true })
			if known == nil || !os.SameFile(known, fi) {
				r.dirty.Store(true) // new, back again, or replaced by another directory
			}
			known = fi

			now := time.Now()
			interval := time.Duration(e.cfg.RescanInterval)
			if r.dirty.Load() || interval > 0 && now.Sub(last) >= interval {
				if now.Before(rest) {
					wait = min(wait, rest.Sub(now))
				} else {
					if !e.scan(ctx, r) {
						return
					}
					// If notifications keep getting lost, spend no more than a
					// fifth of the time on scanning.
					last, rest = now, time.Now().Add(max(minRest, 4*time.Since(now)))
					seen()
					continue
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-r.check:
		case <-time.After(wait):
		}
	}
}

// scan compares everything below a root with the disk. It reports false if the
// engine is closed before it is finished.
func (e *Engine) scan(ctx context.Context, r *root) bool {
	begin := time.Now()
	r.dirty.Store(false) // whatever gets lost from now on needs another scan
	r.unreadable.Store(0)
	r.unwatched.Store(0)

	// Always start with new watches. The old ones may be broken, or belong to a
	// directory that used to have this path.
	e.watch.RemoveRoot(r.path)
	err := e.watch.AddRoot(r.path)
	if err != nil {
		e.log.Warn("cannot follow changes, only scanning from time to time", "root", r.path, "error", err)
	}
	r.set(func(s *RootStatus) { s.Scanning, s.Watched = true, err == nil && e.watch.Mode() != "off" })

	job := e.walker.Walk(r.path)
	select {
	case <-job.Done():
	case <-ctx.Done():
		return false
	}
	took := time.Since(begin)
	r.scans.Add(1)
	r.set(func(s *RootStatus) { s.Scanning, s.Scanned, s.Took = false, begin, took })
	e.log.Info("scanned", "root", r.path, "dirs", job.Dirs(), "took", took,
		"unreadable", r.unreadable.Load(), "unwatched", r.unwatched.Load())
	select {
	case e.saveNow <- struct{}{}:
	default:
	}
	return true
}

// current returns the time up to which the index is known to agree with the
// disk. Before every root has been scanned that is up to the snapshot.
func (e *Engine) current() time.Time {
	t := time.Now()
	for _, r := range e.roots {
		s := r.get()
		switch {
		case !s.checked || s.Online && s.Scanned.IsZero():
			return e.loaded
		case s.Online && (!s.Watched || s.Unwatched > 0 || r.dirty.Load()) && s.Scanned.Before(t):
			t = s.Scanned
		}
	}
	return t
}
