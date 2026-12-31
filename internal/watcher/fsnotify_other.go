//go:build !windows

package watcher

// fsnotifyFixes is empty because the problems only exist on Windows.
type fsnotifyFixes struct{}

// add watches dir. Adding a directory again is cheap and repairs a watch that
// got lost.
func (r *fsnotifyRoot) add(dir string) error { return r.w.Add(dir) }

// remove fails if the directory is gone, but then the watch is gone, too.
func (r *fsnotifyRoot) remove(dir string) { r.w.Remove(dir) }

func (s *fsnotifySource) confused(*fsnotifyRoot, string) bool { return false }
