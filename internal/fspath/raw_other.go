//go:build !windows

package fspath

// Raw is about peculiarities of Windows paths.
func Raw(path string) string { return path }
