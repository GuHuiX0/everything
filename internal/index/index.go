// Package index is the in-memory file index: a tree of names with size and
// modification time, laid out for fast scanning and next to no garbage
// collector work.
//
// It knows nothing about the file system or SQLite. Callers feed it directory
// listings (SyncDir), single changes (Upsert, Remove) or snapshot rows (Load),
// and it keeps track of what has to be written back.
package index

import (
	"sync"

	"github.com/GuHuiX0/everything/internal/fspath"
)

// Entry is a file or directory as read from disk.
type Entry struct {
	Name  string
	Size  int64
	MTime int64 // nanoseconds since the Unix epoch
	IsDir bool
}

// Row is an entry as stored in the snapshot.
type Row struct {
	ID        ID
	Path      string
	NameLower string
	Size      int64
	MTime     int64
	IsDir     bool
}

// Index is safe for concurrent use.
type Index struct {
	// Writers hold wmu for the whole operation and mu only while they modify
	// the columns. That lets Compact build a new copy without blocking
	// searches, which hold mu for reading.
	wmu sync.Mutex
	mu  sync.RWMutex
	c   columns

	// renumbered is set when Compact has changed the IDs, which makes every row
	// of the current snapshot meaningless.
	renumbered bool
}

// New returns an index for the given root directories. The roots must be clean
// absolute paths; one that is inside another has to come before it. Their
// entries appear once they have been loaded from a snapshot or created with
// AddRoots.
func New(roots []string) *Index {
	x := &Index{}
	x.c = newColumns(0, 0)
	for _, r := range roots {
		x.c.roots = append(x.c.roots, root{path: r})
	}
	return x
}

func (x *Index) lock() {
	x.wmu.Lock()
	x.mu.Lock()
}

func (x *Index) unlock() {
	x.mu.Unlock()
	x.wmu.Unlock()
}

// Reset empties the index but keeps the configured roots.
func (x *Index) Reset() {
	x.lock()
	defer x.unlock()
	roots := x.c.roots
	x.c = newColumns(0, 0)
	for _, r := range roots {
		x.c.roots = append(x.c.roots, root{path: r.path})
	}
	x.renumbered = true
}

// AddRoots creates the entries of roots that do not have one yet.
func (x *Index) AddRoots() {
	x.lock()
	defer x.unlock()
	for i := range x.c.roots {
		if x.c.roots[i].id == 0 {
			x.c.addRoot(i, Entry{IsDir: true})
		}
	}
}

func (c *columns) addRoot(i int, e Entry) ID {
	_, name := fspath.Split(c.roots[i].path)
	id := c.add(0, name, e)
	c.roots[i].id = id
	c.markChanged(id)
	return id
}

// SyncResult says what SyncDir changed.
type SyncResult struct {
	Added, Updated, Removed int

	// NewDirs has the names of the subdirectories that were added. Nothing is
	// known about what is in them.
	NewDirs []string

	// RemovedDirs has the full path of every directory that is gone, nested
	// ones included.
	RemovedDirs []string
}

// SyncDir sets the modification time of dir and makes its children match a
// complete listing. Missing children are removed together with everything below
// them. It reports false, and changes nothing, if dir is not in the index.
func (x *Index) SyncDir(dir string, mtime int64, entries []Entry) (res SyncResult, ok bool) {
	x.lock()
	defer x.unlock()
	c := &x.c
	d := c.find(dir)
	if d == 0 || !c.isDir(d) {
		return res, false
	}
	c.update(d, Entry{MTime: mtime})
	for i := range entries {
		e := &entries[i]
		// Names are compared exactly even where the file system folds case. A
		// file renamed from "A" to "a" is then an addition plus a removal.
		id, _ := c.lookup(d, e.Name)
		if id != 0 && c.isDir(id) != e.IsDir {
			id = 0 // a file took a directory's name or vice versa: replace it
		}
		if id == 0 {
			if id = c.add(d, e.Name, *e); id == 0 {
				continue
			}
			c.markChanged(id)
			res.Added++
			if e.IsDir {
				res.NewDirs = append(res.NewDirs, e.Name)
			}
		} else if c.update(id, *e) {
			res.Updated++
		}
		c.flags[id] |= flagSeen
	}
	for id := c.link[d].child; id != 0; {
		next := c.link[id].next
		if c.flags[id]&flagSeen != 0 {
			c.flags[id] &^= flagSeen
		} else {
			res.Removed += c.remove(id, &res.RemovedDirs)
		}
		id = next
	}
	return res, true
}

// UpsertResult says what Upsert did.
type UpsertResult int

const (
	Unchanged UpsertResult = iota // the entry was already up to date
	Updated                       // size or modification time changed
	Added                         // the entry is new
	// NoParent means the containing directory is not in the index.
	NoParent
	// CaseConflict means the directory already has an entry whose name differs
	// only in case, on a file system where that must be the same file. Listing
	// the directory again is the only way to tell what it is called now.
	CaseConflict
)

// Upsert adds or updates the entry at path. If a file has become a directory or
// the other way round, the old entry is removed first and the paths of removed
// directories are returned.
func (x *Index) Upsert(path string, e Entry) (res UpsertResult, removedDirs []string) {
	x.lock()
	defer x.unlock()
	c := &x.c
	for _, r := range c.roots {
		if r.id != 0 && fspath.Equal(r.path, path) {
			if c.update(r.id, e) {
				return Updated, nil
			}
			return Unchanged, nil
		}
	}
	dir, name := fspath.Split(path)
	d := c.find(dir)
	if d == 0 || !c.isDir(d) {
		return NoParent, nil
	}
	id, folded := c.lookup(d, name)
	if id == 0 && folded != 0 && fspath.FoldCase {
		return CaseConflict, nil
	}
	if id != 0 && c.isDir(id) == e.IsDir {
		if c.update(id, e) {
			return Updated, nil
		}
		return Unchanged, nil
	}
	if id != 0 {
		c.remove(id, &removedDirs)
	}
	if id = c.add(d, name, e); id == 0 {
		return Unchanged, removedDirs
	}
	c.markChanged(id)
	return Added, removedDirs
}

// Remove deletes the entry at path and everything below it. It returns the
// number of entries removed and the paths of the directories among them. Roots
// are never removed.
func (x *Index) Remove(path string) (n int, removedDirs []string) {
	x.lock()
	defer x.unlock()
	id := x.c.find(path)
	if id == 0 || x.c.parent[id] == 0 {
		return 0, nil
	}
	n = x.c.remove(id, &removedDirs)
	return n, removedDirs
}

// HasDir reports whether path is an indexed directory.
func (x *Index) HasDir(path string) bool {
	x.mu.RLock()
	defer x.mu.RUnlock()
	id := x.c.find(path)
	return id != 0 && x.c.isDir(id)
}

// Stats describes the size of an index.
type Stats struct {
	Files, Dirs int
	Removed     int // slots held by removed entries until the next Compact
	Unsaved     int // changes not yet taken with TakeChanges
	Bytes       int // memory reserved for the columns
}

// Stats returns the current size.
func (x *Index) Stats() Stats {
	x.mu.RLock()
	defer x.mu.RUnlock()
	c := &x.c
	return Stats{
		Files: c.files, Dirs: c.folders, Removed: c.dead, Unsaved: len(c.changed),
		Bytes: 8*cap(c.sig) + 4*cap(c.parent) + cap(c.flags) + 4*cap(c.off) + 4*cap(c.size) +
			16*cap(c.meta) + 12*cap(c.link) + cap(c.arena) + 4*cap(c.slots) + 4*cap(c.dirs) + 4*cap(c.changed),
	}
}
