//go:build !windows

package watcher

import (
	"errors"
	"os"
	"sync"
	"syscall"
)

// fsnotifyFixes works around a problem of fsnotify 1.9.0 with inotify, which
// watches directories, not paths. If a directory is being watched under another
// path already, Add does nothing, without saying so: changes go on being
// reported under the old path, and not at all once that has been removed.
//
// Everything inside a directory that was renamed is in this state until the old
// paths are removed, and a scan can be faster than that. So a watch is only
// added after the one for the directory's old path has been removed.
type fsnotifyFixes struct {
	mu    sync.Mutex
	paths map[fileID]string // path under which each directory was added
	ids   map[string]fileID // the reverse
}

type fileID struct{ dev, ino uint64 }

// add watches dir. Adding a directory again is cheap and repairs a watch that
// got lost.
func (r *fsnotifyRoot) add(dir string) error {
	id, err := identify(dir)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if path, known := r.paths[id]; known && path != dir {
		r.forget(path) // where dir was before
	}
	if old, known := r.ids[dir]; known && old != id {
		r.forget(dir) // the directory that was here before
	}
	if err := r.w.Add(dir); err != nil {
		return err
	}
	if r.paths == nil {
		r.paths, r.ids = map[fileID]string{}, map[string]fileID{}
	}
	r.paths[id], r.ids[dir] = dir, id
	return nil
}

func (r *fsnotifyRoot) remove(dir string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forget(dir)
}

func (r *fsnotifyRoot) forget(dir string) {
	r.w.Remove(dir) // fails if the directory is gone, but then the watch is gone, too
	delete(r.paths, r.ids[dir])
	delete(r.ids, dir)
}

func (s *fsnotifySource) confused(*fsnotifyRoot, string) bool { return false }

// harmless recognises the error that fsnotify reports when it wants to stop
// watching a directory that was renamed, but it has been deleted since then.
// Nothing is missed in that case.
func harmless(err error) bool { return errors.Is(err, syscall.EINVAL) }

func identify(dir string) (id fileID, err error) {
	fi, err := os.Lstat(dir)
	if err != nil {
		return id, err
	}
	st := fi.Sys().(*syscall.Stat_t)
	return fileID{uint64(st.Dev), uint64(st.Ino)}, nil
}
