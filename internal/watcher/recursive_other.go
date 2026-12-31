//go:build !windows

package watcher

func newRecursive(*Watcher) source { return nil }

// longName is about 8.3 file names, which only exist on Windows.
func longName(path string) (string, bool) { return path, true }
