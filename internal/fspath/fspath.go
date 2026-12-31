// Package fspath has the few path operations the index needs on every entry.
//
// They assume clean, absolute paths (config.Load guarantees that for roots, and
// everything else is built from a root), which makes them much cheaper than
// their path/filepath equivalents: no cleaning, and no allocation unless a new
// string is really needed.
package fspath

import (
	"path/filepath"
	"runtime"
	"strings"
)

// Sep is the path separator as a byte.
const Sep = byte(filepath.Separator)

// FoldCase is true where the file system normally treats "A.txt" and "a.txt"
// as the same file.
const FoldCase = runtime.GOOS == "windows" || runtime.GOOS == "darwin"

// Join appends name to dir.
func Join(dir, name string) string {
	if dir != "" && dir[len(dir)-1] == Sep { // a drive root such as `D:\`
		return dir + name
	}
	return dir + string(Sep) + name
}

// Split is the inverse of Join. The directory keeps its trailing separator only
// if it is a drive or file system root. A path without a parent is returned as
// ("", path).
func Split(path string) (dir, name string) {
	i := strings.LastIndexByte(path, Sep)
	if i < 0 {
		return "", path
	}
	dir, name = path[:i], path[i+1:]
	if name == "" {
		return "", path // already a root
	}
	if dir == "" || (runtime.GOOS == "windows" && dir[len(dir)-1] == ':') {
		dir = path[:i+1]
	}
	return dir, name
}

// Equal compares two paths or names the way the file system does.
func Equal(a, b string) bool {
	if FoldCase {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// Rel returns the part of path below root. It reports false if path is neither
// root itself (which yields "") nor inside it.
func Rel(root, path string) (string, bool) {
	if len(path) < len(root) || !Equal(path[:len(root)], root) {
		return "", false
	}
	rel := path[len(root):]
	switch {
	case rel == "" || root[len(root)-1] == Sep:
		return rel, true
	case rel[0] == Sep:
		return rel[1:], true
	}
	return "", false // `C:\foobar` is not inside `C:\foo`
}
