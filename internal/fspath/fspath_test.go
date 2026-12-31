package fspath

import (
	"runtime"
	"testing"
)

// p turns a slash path into a native one: "/a/b" is `C:\a\b` on Windows.
func p(s string) string {
	if runtime.GOOS != "windows" {
		return s
	}
	b := []byte(s)
	for i := range b {
		if b[i] == '/' {
			b[i] = '\\'
		}
	}
	if len(b) > 0 && b[0] == '\\' {
		return "C:" + string(b)
	}
	return string(b)
}

func TestSplitJoin(t *testing.T) {
	for _, c := range []struct{ path, dir, name string }{
		{"/a/b/c.txt", "/a/b", "c.txt"},
		{"/a", "/", "a"},
		{"/", "", "/"},
		{"name", "", "name"},
	} {
		dir, name := Split(p(c.path))
		if dir != p(c.dir) || name != p(c.name) && !(c.name == "/" && name == p("/")) {
			t.Errorf("Split(%q) = %q, %q", p(c.path), dir, name)
		}
		if dir != "" && Join(dir, name) != p(c.path) {
			t.Errorf("Join(%q, %q) = %q", dir, name, Join(dir, name))
		}
	}
}

func TestRel(t *testing.T) {
	for _, c := range []struct {
		root, path, rel string
		ok              bool
	}{
		{"/a/b", "/a/b", "", true},
		{"/a/b", "/a/b/c/d", "c/d", true},
		{"/", "/a/b", "a/b", true},
		{"/a/foo", "/a/foobar", "", false},
		{"/a/foo", "/a/foobar/x", "", false},
		{"/a/foo", "/a", "", false},
	} {
		rel, ok := Rel(p(c.root), p(c.path))
		if rel != p(c.rel) || ok != c.ok {
			t.Errorf("Rel(%q, %q) = %q, %v", p(c.root), p(c.path), rel, ok)
		}
	}
	if _, ok := Rel(p("/A/Foo"), p("/a/foo/x")); ok != FoldCase {
		t.Errorf("case-insensitive Rel = %v, want %v", ok, FoldCase)
	}
}
