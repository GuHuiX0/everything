//go:build !windows

package watcher

func newRecursive(*Watcher) source { return nil }
