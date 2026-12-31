package fspath

import "strings"

// Raw returns the form of a path that Windows passes on to the file system as it
// is. Otherwise paths longer than 260 characters are refused, and names such as
// "aux" or "notes." mean something else than the file that is called that.
func Raw(path string) string {
	switch {
	case strings.HasPrefix(path, `\\?\`):
		return path
	case strings.HasPrefix(path, `\\`):
		return `\\?\UNC\` + path[2:]
	}
	return `\\?\` + path
}
