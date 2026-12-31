// Package engine keeps an index in step with the disk: it loads the snapshot,
// scans, follows changes, and saves.
//
// The disk is always right. A notification only says where to look, and what is
// found there replaces what the index has. Each look at a directory and the
// update that follows from it happen under a lock for that directory, so what
// was seen earlier can never overwrite what was seen later.
package engine

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/GuHuiX0/everything/internal/config"
	"github.com/GuHuiX0/everything/internal/fspath"
	"github.com/GuHuiX0/everything/internal/index"
	"github.com/GuHuiX0/everything/internal/scanner"
	"github.com/GuHuiX0/everything/internal/search"
	"github.com/GuHuiX0/everything/internal/store"
	"github.com/GuHuiX0/everything/internal/watcher"
)

// ErrInUse is returned by Start if another process is keeping the same snapshot
// up to date.
var ErrInUse = errors.New("another instance is already running")

const (
	quiet   = 250 * time.Millisecond // see watcher.Options
	maxWait = 2 * time.Second
)

// Engine is safe for concurrent use.
type Engine struct {
	cfg    config.Config
	log    *slog.Logger
	ignore *scanner.Ignore
	index  *index.Index
	store  *store.Store
	watch  *watcher.Watcher
	walker *scanner.Walker
	roots  []*root // the longest path first
	unlock func()

	cancel context.CancelFunc // ends the goroutines in wg
	wg     sync.WaitGroup

	// Each directory belongs to one of these locks, see lock.
	locks [256]sync.Mutex
	seed  maphash.Seed

	unseen  sync.WaitGroup // roots that have not been scanned or found missing yet
	ready   chan struct{}
	saveNow chan struct{}

	loaded time.Time // up to when the snapshot was right, see Status.Current

	mu      sync.Mutex
	saved   time.Time
	saveErr error
}

// Start loads the snapshot and begins to bring it up to date in the background.
// When it returns, everything that was in the snapshot can be found.
func Start(cfg config.Config, log *slog.Logger) (*Engine, error) {
	ignore, err := scanner.NewIgnore(cfg.Ignore)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	unlock, err := lockFile(lockPath(cfg.DataDir), false)
	for try := 0; try < 5 && errors.Is(err, ErrInUse); try++ { // may just be Running
		time.Sleep(20 * time.Millisecond)
		unlock, err = lockFile(lockPath(cfg.DataDir), false)
	}
	if err != nil {
		return nil, err
	}
	st, err := store.Open(databasePath(cfg))
	if err != nil {
		unlock()
		return nil, err
	}
	e := &Engine{
		cfg: cfg, log: log, ignore: ignore, index: index.New(cfg.Roots), store: st, unlock: unlock,
		seed: maphash.MakeSeed(), ready: make(chan struct{}), saveNow: make(chan struct{}, 1),
	}
	e.watch, err = watcher.New(watcher.Options{
		Mode: cfg.Watch, Roots: cfg.Roots, MaxWatches: cfg.MaxWatches, Quiet: quiet, MaxWait: maxWait, Log: log,
		Ignore: func(root, path string) bool { return ignore.Below(root, path, false) },
	})
	if err != nil {
		st.Close()
		unlock()
		return nil, err
	}
	e.load()

	e.walker = scanner.NewWalker(cfg.Workers, e.visit)
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	for _, path := range cfg.Roots {
		r := &root{path: path, check: make(chan struct{}, 1)}
		r.status.Path = path
		e.roots = append(e.roots, r)
		e.unseen.Add(1)
	}
	for _, r := range e.roots {
		e.wg.Go(func() { e.tend(ctx, r) })
	}
	e.wg.Go(func() { e.follow(ctx) })
	e.wg.Go(func() { e.keepSaved(ctx) })
	go func() {
		e.unseen.Wait()
		close(e.ready)
	}()
	return e, nil
}

// load fills the index from the snapshot. If something is wrong with it, the
// program starts with an empty index and the scan finds everything again.
func (e *Engine) load() {
	begin := time.Now()
	n, err := e.store.Load(context.Background(), e.index)
	if err == nil {
		e.loaded, err = e.store.LastScan(settings(e.cfg))
	}
	if err != nil {
		e.log.Warn("cannot use the snapshot, starting over", "error", err)
		e.index.Reset() // also makes the next Save write everything
		if errors.Is(err, store.ErrDamaged) {
			if err := e.store.Recreate(); err != nil {
				e.log.Error("cannot create a new snapshot", "error", err)
			}
		}
	}
	e.index.AddRoots()
	e.log.Info("snapshot loaded", "entries", n, "took", time.Since(begin))
}

// Close stops all work and saves the index.
func (e *Engine) Close() error {
	e.cancel()
	e.walker.Close()
	e.wg.Wait()
	e.watch.Close()
	e.save(true)
	err := errors.Join(e.saveErr, e.store.Close())
	e.unlock()
	return err
}

// Running reports whether an Engine is using a data directory, in whatever
// process.
func Running(dataDir string) bool {
	if _, err := os.Stat(lockPath(dataDir)); err != nil {
		return false
	}
	unlock, err := lockFile(lockPath(dataDir), true)
	if err == nil {
		unlock()
	}
	return errors.Is(err, ErrInUse)
}

// Ready is closed when every root was compared with the disk once or found to be
// missing. Until then the index is as old as the snapshot.
func (e *Engine) Ready() <-chan struct{} { return e.ready }

// Search looks up a query as described in package search.
func (e *Engine) Search(ctx context.Context, query string, opt search.Options) (search.Result, error) {
	return Search(ctx, e.index, query, opt)
}

// Search looks up a query in an index that was loaded with Snapshot.
func Search(ctx context.Context, x *index.Index, query string, opt search.Options) (search.Result, error) {
	q, err := search.Parse(query)
	if err != nil {
		return search.Result{}, err
	}
	return search.Run(ctx, x, q, opt)
}

// Snapshot loads what was saved last without looking at the files themselves. The
// time says up to when it is known to be right. It is zero if there has not been
// a complete scan with these settings.
func Snapshot(ctx context.Context, cfg config.Config) (*index.Index, time.Time, error) {
	x := index.New(cfg.Roots)
	path := databasePath(cfg)
	if _, err := os.Stat(path); err != nil {
		return x, time.Time{}, nil
	}
	st, err := store.Open(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer st.Close()
	when, err := st.LastScan(settings(cfg))
	if err != nil {
		return nil, time.Time{}, err
	}
	if _, err := st.Load(ctx, x); err != nil {
		return nil, time.Time{}, err
	}
	return x, when, nil
}

func databasePath(cfg config.Config) string { return filepath.Join(cfg.DataDir, "index.db") }
func lockPath(dataDir string) string        { return filepath.Join(dataDir, "lock") }

// settings is everything that determines what ends up in the snapshot.
func settings(cfg config.Config) string {
	return fmt.Sprintf("roots %q ignore %q", cfg.Roots, cfg.Ignore)
}

// lock locks the contents of a directory. Never lock two at the same time.
func (e *Engine) lock(dir string) *sync.Mutex {
	if fspath.FoldCase {
		dir = strings.ToLower(dir)
	}
	mu := &e.locks[maphash.String(e.seed, dir)%uint64(len(e.locks))]
	mu.Lock()
	return mu
}

func (e *Engine) rootOf(path string) *root {
	for _, r := range e.roots {
		if _, ok := fspath.Rel(r.path, path); ok {
			return r
		}
	}
	return nil
}

// Status describes what an Engine is doing.
type Status struct {
	Files      int `json:"files"`
	Dirs       int `json:"dirs"`
	IndexBytes int `json:"index_bytes"`

	// Current says up to when the index is known to be right. It is zero, and
	// the index incomplete, before the very first scan is finished.
	Current time.Time `json:"current,omitzero"`

	Watch     string       `json:"watch"`        // see config.Config
	Watched   int          `json:"watched_dirs"` // directories with a watch of their own
	Roots     []RootStatus `json:"roots"`
	Unsaved   int          `json:"unsaved"` // changes since the last save
	Saved     time.Time    `json:"saved,omitzero"`
	SaveError string       `json:"save_error,omitempty"`
}

// Status returns the current status. The error is always nil.
func (e *Engine) Status(context.Context) (Status, error) {
	x := e.index.Stats()
	s := Status{
		Files: x.Files, Dirs: x.Dirs, IndexBytes: x.Bytes, Unsaved: x.Unsaved, Current: e.current(),
		Watch: e.watch.Mode(), Watched: e.watch.Watched(),
	}
	for _, r := range e.roots {
		s.Roots = append(s.Roots, r.get())
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	s.Saved = e.saved
	if e.saveErr != nil {
		s.SaveError = e.saveErr.Error()
	}
	return s, nil
}
