package watcher

import (
	"errors"
	"io/fs"
	"sync"
	"sync/atomic"

	"github.com/fsnotify/fsnotify"
)

var (
	errTooMany = errors.New("limit of watched directories reached") // Options.MaxWatches
	errNoRoot  = errors.New("root directory is not being watched")  // addRoot failed

	// errMoved is returned by fsnotifyRoot.add for a directory that is being
	// watched under another path and will go on to be.
	errMoved = errors.New("directory was moved")
)

// fsnotifySource watches individual directories with github.com/fsnotify/fsnotify.
type fsnotifySource struct {
	sink *Watcher

	mu    sync.Mutex
	roots map[string]*fsnotifyRoot
	count int // directories in all roots
	wg    sync.WaitGroup
}

// fsnotifyRoot has a separate fsnotify.Watcher for each root. fsnotify does not
// say where notifications were lost; this way it is at least known which root to
// scan again.
type fsnotifyRoot struct {
	w     *fsnotify.Watcher
	dirs  map[string]bool // guarded by fsnotifySource.mu
	stale atomic.Bool     // paths are wrong, a new Watcher is needed
	fsnotifyFixes

	// use is held for reading while directories are added and removed and for
	// writing during Close. On Windows, an Add that coincides with Close may
	// never return.
	use sync.RWMutex
}

func newFSNotify(sink *Watcher) source {
	return &fsnotifySource{sink: sink, roots: map[string]*fsnotifyRoot{}}
}

func (s *fsnotifySource) addRoot(root string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.roots[root] != nil {
		return nil
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	r := &fsnotifyRoot{w: w, dirs: map[string]bool{}}
	s.roots[root] = r
	s.wg.Go(func() { s.drain(root, r) })
	return nil
}

// drain passes notifications on. It has to keep up with the kernel, and on
// Windows Add blocks until all events before it have been received. So nothing
// here may wait for anything, least of all for a goroutine that calls Add.
func (s *fsnotifySource) drain(root string, r *fsnotifyRoot) {
	for {
		select {
		case ev, ok := <-r.w.Events:
			if !ok {
				return
			}
			// fsnotify stops watching a directory that is renamed. If there is
			// one under this name now, it has to be added, like a new one.
			s.sink.changed(root, ev.Name, ev.Has(fsnotify.Create|fsnotify.Rename))
			if ev.Has(fsnotify.Rename) && s.confused(r, ev.Name) {
				s.restart(root, r)
			}
		case err, ok := <-r.w.Errors:
			if !ok {
				return
			}
			if harmless(err) {
				continue
			}
			// The usual one is ErrEventOverflow. Whatever else it is, there is
			// no telling what has been missed.
			s.sink.opt.Log.Warn("watching for changes: "+err.Error(), "root", root)
			s.sink.lost(root)
		}
	}
}

// restart asks for a new scan of the root, which begins with a new Watcher.
func (s *fsnotifySource) restart(root string, r *fsnotifyRoot) {
	if !r.stale.Swap(true) {
		s.sink.lost(root)
	}
}

func (s *fsnotifySource) addDir(root, dir string) error {
	s.mu.Lock()
	r := s.roots[root]
	full := r != nil && !r.dirs[dir] && s.count >= s.sink.opt.MaxWatches
	s.mu.Unlock()
	if r == nil {
		return errNoRoot
	}
	if full {
		return errTooMany
	}
	r.use.RLock()
	defer r.use.RUnlock()
	err := r.add(dir)
	switch {
	case err == nil:
		s.mu.Lock()
		if !r.dirs[dir] && s.roots[root] == r {
			r.dirs[dir] = true
			s.count++
		}
		s.mu.Unlock()
	case errors.Is(err, errMoved):
		s.restart(root, r)
		return nil
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, fsnotify.ErrClosed):
		return nil
	}
	return err
}

func (s *fsnotifySource) removeDir(root, dir string) {
	s.mu.Lock()
	r := s.roots[root]
	known := r != nil && r.dirs[dir]
	if known {
		delete(r.dirs, dir)
		s.count--
	}
	s.mu.Unlock()
	if known {
		r.use.RLock()
		r.remove(dir)
		r.use.RUnlock()
	}
}

func (s *fsnotifySource) removeRoot(root string) {
	s.mu.Lock()
	r := s.roots[root]
	delete(s.roots, root)
	if r != nil {
		s.count -= len(r.dirs)
	}
	s.mu.Unlock()
	if r != nil {
		r.use.Lock()
		r.w.Close()
		r.use.Unlock()
	}
}

func (s *fsnotifySource) watched() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.count
}

func (s *fsnotifySource) close() {
	s.mu.Lock()
	var roots []string
	for root := range s.roots {
		roots = append(roots, root)
	}
	s.mu.Unlock()
	for _, root := range roots {
		s.removeRoot(root)
	}
	s.wg.Wait()
}
