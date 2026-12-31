//go:build !windows

package fspath

// Raw is about peculiarities of Windows paths.
func Raw(path string) string { return path }

// Long is about 8.3 file names, which only exist on Windows.
func Long(_, path string) (string, bool) { return path, true }
