package scanner

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/GuHuiX0/everything/internal/fspath"
)

// Ignore holds the rules for what never enters the index. Case is ignored. A
// rule has one of three forms:
//
//	node_modules/    directories with this name, wherever they are
//	~$*   *.tmp      files and directories whose name matches the pattern
//	C:\Build\Output  exactly this path and everything below it
//
// The first two may contain the wildcards *, ? and [a-z].
type Ignore struct {
	names []nameRules // [0] applies to everything, [1] to directories only
	paths map[string]bool

	// bases has the last component of every path in paths. Checking it first
	// avoids assembling the full path of each entry.
	bases map[string]bool
}

type nameRules struct {
	exact    map[string]bool
	prefixes []string // from "x*"
	suffixes []string // from "*x"
	patterns []string
}

// NewIgnore compiles rules. Paths must be absolute and clean already.
func NewIgnore(rules []string) (*Ignore, error) {
	ig := &Ignore{
		names: []nameRules{{exact: map[string]bool{}}, {exact: map[string]bool{}}},
		paths: map[string]bool{},
		bases: map[string]bool{},
	}
	for _, rule := range rules {
		r := strings.ToLower(filepath.FromSlash(rule))
		sep := string(fspath.Sep)
		name := strings.TrimSuffix(r, sep)
		if name == "" {
			return nil, fmt.Errorf("ignore rule %q is empty", rule)
		}
		if strings.Contains(name, sep) {
			if !filepath.IsAbs(name) {
				return nil, fmt.Errorf("ignore rule %q must be a name or an absolute path", rule)
			}
			_, base := fspath.Split(name)
			ig.paths[name], ig.bases[base] = true, true
			continue
		}
		set := &ig.names[0]
		if name != r {
			set = &ig.names[1]
		}
		if _, err := filepath.Match(name, ""); err != nil {
			return nil, fmt.Errorf("ignore rule %q: %w", rule, err)
		}
		const wild = "*?["
		switch rest := strings.Trim(name, "*"); {
		case !strings.ContainsAny(name, wild):
			set.exact[name] = true
		case name == "*"+rest && !strings.ContainsAny(rest, wild):
			set.suffixes = append(set.suffixes, rest)
		case name == rest+"*" && !strings.ContainsAny(rest, wild):
			set.prefixes = append(set.prefixes, rest)
		default:
			set.patterns = append(set.patterns, name)
		}
	}
	return ig, nil
}

func (n *nameRules) match(name string) bool {
	if n.exact[name] {
		return true
	}
	for _, p := range n.prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	for _, s := range n.suffixes {
		if strings.HasSuffix(name, s) {
			return true
		}
	}
	for _, p := range n.patterns {
		if ok, _ := filepath.Match(p, name); ok {
			return true
		}
	}
	return false
}

// Match reports whether the entry called name in directory dir is ignored.
func (ig *Ignore) Match(dir, name string, isDir bool) bool {
	low := strings.ToLower(name)
	return ig.names[0].match(low) ||
		isDir && ig.names[1].match(low) ||
		ig.bases[low] && ig.paths[strings.ToLower(fspath.Join(dir, name))]
}

// Below reports whether path, or any directory between it and root, is ignored.
// It works on the path alone, so rules for directories are applied to the last
// component only if isDir is set. The root itself is never ignored.
func (ig *Ignore) Below(root, path string, isDir bool) bool {
	rel, ok := fspath.Rel(root, path)
	for dir := root; ok && rel != ""; {
		name, rest, more := strings.Cut(rel, string(fspath.Sep))
		if ig.Match(dir, name, more || isDir) {
			return true
		}
		dir, rel = fspath.Join(dir, name), rest
	}
	return false
}
