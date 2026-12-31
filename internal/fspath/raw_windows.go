package fspath

import (
	"strings"

	"golang.org/x/sys/windows"
)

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

// Long replaces 8.3 short names such as PROGRA~1 with the real ones in the part
// of path that is below dir. dir stays as it is, so that the result can still be
// recognised as being in it. Long reports false if path does not exist, because
// then there is no way to find out.
func Long(dir, path string) (string, bool) {
	rel, _ := Rel(dir, path)
	if !hasShortName(rel) {
		return path, true
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return path, true
	}
	buf := make([]uint16, 1024)
	for {
		n, err := windows.GetLongPathName(p, &buf[0], uint32(len(buf)))
		if err != nil {
			return path, false
		}
		if int(n) <= len(buf) {
			break
		}
		buf = make([]uint16, n)
	}
	// Names in dir have been replaced, too, but there are as many as before.
	names := strings.Split(windows.UTF16ToString(buf), `\`)
	names = names[len(names)-strings.Count(rel, `\`)-1:]
	return Join(dir, strings.Join(names, `\`)), true
}

// hasShortName looks for a ~ with a digit after it. All short names that Windows
// makes up have that, and few others.
func hasShortName(path string) bool {
	for {
		_, after, found := strings.Cut(path, "~")
		if !found {
			return false
		}
		if after != "" && '0' <= after[0] && after[0] <= '9' {
			return true
		}
		path = after
	}
}
