package engine

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"syscall"

	"github.com/GuHuiX0/everything/internal/fspath"
	"github.com/GuHuiX0/everything/internal/index"
	"github.com/GuHuiX0/everything/internal/scanner"
	"github.com/GuHuiX0/everything/internal/watcher"
)

// gone tells whether an error means that a file or directory does not exist.
func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// visit is the walker's callback. It handles one directory and returns the ones
// inside it.
func (e *Engine) visit(dir string) []string {
	subdirs, _, err := e.syncDir(dir)
	if gone(err) && dir != e.rootOf(dir).path {
		u := e.newUpdate()
		u.refresh(dir, false)
		u.finish()
	}
	for i, name := range subdirs {
		subdirs[i] = fspath.Join(dir, name)
	}
	return subdirs
}

// syncDir makes the index agree with a directory. It returns the names of all
// subdirectories to descend into and of those that are new.
//
// If the directory cannot be read, for example because access is denied, what is
// known about it stays as it is.
func (e *Engine) syncDir(dir string) (subdirs, added []string, err error) {
	r := e.rootOf(dir)
	defer e.lock(dir).Unlock()

	// Watch first, then read. The other way round, something could change in
	// between and never be noticed.
	if err := e.watch.AddDir(dir); err != nil {
		if r.unwatched.Add(1) == 1 {
			e.log.Warn("cannot watch every directory, the others are only scanned from time to time", "first", dir, "error", err)
		}
	}
	l, err := scanner.List(dir, e.ignore)
	if err != nil {
		if gone(err) {
			e.watch.RemoveDirs([]string{dir})
		} else {
			r.unreadable.Add(1)
			e.log.Debug("cannot read directory", "error", err)
		}
		return nil, nil, err
	}
	res, ok := e.index.SyncDir(dir, l.MTime, l.Entries)
	if !ok { // it was removed from the index in the meantime
		e.watch.RemoveDirs([]string{dir})
		return nil, nil, nil
	}
	e.watch.RemoveDirs(res.RemovedDirs)
	return l.Subdirs, res.NewDirs, nil
}

// follow handles notifications.
func (e *Engine) follow(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case b := <-e.watch.Batches():
			e.apply(b)
		}
	}
}

func (e *Engine) apply(b watcher.Batch) {
	e.log.Debug("changes", "files", len(b.Changes), "dirs", len(b.Dirs), "trees", b.Trees)
	u := e.newUpdate()
	// This puts directories before their contents, which often makes it
	// unnecessary to look at the contents one by one.
	slices.SortFunc(b.Changes, func(a, b watcher.Change) int { return strings.Compare(a.Path, b.Path) })
	for _, c := range b.Changes {
		if !u.covered(c.Path) {
			u.refresh(c.Path, c.Created)
		}
	}
	for _, d := range b.Dirs {
		if !u.covered(d.Path) {
			u.relist(d)
		}
	}
	u.finish()
	for _, tree := range b.Trees {
		e.rootOf(tree).markDirty()
	}
}

// update is a number of changes that are handled together.
type update struct {
	e *Engine

	// scan lists directories to scan completely. That starts only at the end:
	// by then, everything that was moved has been forgotten under its old path,
	// and watches can be added for the new one.
	scan []string

	// done has the directories in scan and those that do not exist any more.
	done map[string]bool

	// touched are directories in which something came or went. This changes
	// their own modification time.
	touched map[string]bool
}

func (e *Engine) newUpdate() *update {
	return &update{e: e, done: map[string]bool{}, touched: map[string]bool{}}
}

// covered reports whether path is, or is inside, a directory in done.
func (u *update) covered(path string) bool {
	for path != "" {
		if u.done[path] {
			return true
		}
		path, _ = fspath.Split(path)
	}
	return false
}

// refresh looks at a single file or directory. The contents of a directory are
// scanned if it is new, or if created says that it might be another one than
// before.
func (u *update) refresh(path string, created bool) {
	e := u.e
	r := e.rootOf(path)
	if r == nil {
		return
	}
	if fspath.Equal(path, r.path) {
		r.poke()
		return
	}
	dir, _ := fspath.Split(path)

	mu := e.lock(dir)
	entry, ok, descend, err := scanner.Stat(path, e.ignore)
	missing := gone(err)
	if err != nil && !(missing && r.exists()) {
		mu.Unlock()
		return // no way to tell, so leave it as it is
	}
	var res index.UpsertResult
	var removed int
	var removedDirs []string
	if ok {
		res, removedDirs = e.index.Upsert(path, entry)
	} else {
		removed, removedDirs = e.index.Remove(path)
	}
	e.watch.RemoveDirs(removedDirs)
	mu.Unlock()

	if created || missing || removed > 0 || res == index.Added {
		u.touched[dir] = true
	}
	switch {
	case !ok:
		u.done[path] = missing
	case res == index.NoParent:
		u.refresh(dir, true)
	case res == index.CaseConflict:
		u.relist(watcher.Dir{Path: dir})
	case descend && (created || res == index.Added):
		u.scan = append(u.scan, path)
		u.done[path] = true
	}
}

// relist reads a directory again in which a lot has changed.
func (u *update) relist(d watcher.Dir) {
	if u.e.rootOf(d.Path) == nil {
		return
	}
	subdirs, added, err := u.e.syncDir(d.Path)
	if gone(err) {
		u.refresh(d.Path, false)
	}
	scan := map[string]bool{}
	for _, name := range added {
		scan[name] = true
	}
	for _, name := range subdirs {
		if scan[name] || d.Created[name] {
			path := fspath.Join(d.Path, name)
			u.scan = append(u.scan, path)
			u.done[path] = true
		}
	}
}

func (u *update) finish() {
	for len(u.touched) > 0 {
		dirs := u.touched
		u.touched = map[string]bool{}
		for dir := range dirs {
			if !u.covered(dir) {
				u.refresh(dir, false)
			}
		}
	}
	if len(u.scan) > 0 {
		u.e.walker.Walk(u.scan...)
	}
}
