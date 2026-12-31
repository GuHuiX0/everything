package index

import (
	"slices"

	"github.com/GuHuiX0/everything/internal/fspath"
)

// Loader feeds snapshot rows into an index. The index can be searched while it
// is being loaded.
type Loader struct {
	x      *Index
	dir    string // directory of the previous row; rows arrive grouped by directory
	parent ID
}

// NewLoader prepares x, which must be empty, for about n rows.
func (x *Index) NewLoader(n int) *Loader {
	x.lock()
	defer x.unlock()
	roots := x.c.roots
	x.c = newColumns(n, n*28)
	x.c.roots = roots
	return &Loader{x: x}
}

// Add loads rows, which must arrive in ascending ID order and keep their IDs.
// A row that no longer has a place - its root is not configured any more, or its
// directory is missing - is scheduled for deletion from the snapshot instead.
func (l *Loader) Add(rows []Row) {
	l.x.lock()
	defer l.x.unlock()
	c := &l.x.c
	for i := range rows {
		r := &rows[i]
		if r.ID < ID(len(c.sig)) || r.ID == tombstone {
			continue // out of order: not written by us
		}
		c.skip(r.ID - 1)
		if l.add(c, r) == 0 {
			c.skip(r.ID)
			c.markChanged(r.ID)
		}
	}
}

func (l *Loader) add(c *columns, r *Row) ID {
	e := Entry{Size: r.Size, MTime: r.MTime, IsDir: r.IsDir}
	dir, name := fspath.Split(r.Path)
	if dir != l.dir || l.parent == 0 {
		l.dir, l.parent = dir, c.find(dir)
	}
	if l.parent == 0 {
		for i := range c.roots {
			if c.roots[i].id == 0 && fspath.Equal(c.roots[i].path, r.Path) && r.IsDir {
				id := c.addRoot(i, e)
				c.flags[id] &^= flagDirty // it is in the snapshot already
				c.changed = c.changed[:len(c.changed)-1]
				return id
			}
		}
		return 0
	}
	if exact, _ := c.lookup(l.parent, name); exact != 0 || !c.isDir(l.parent) {
		return 0
	}
	return c.add(l.parent, name, e)
}

// Read copies the current state of the given entries, appending live ones to
// rows and the IDs of removed ones to gone.
func (x *Index) Read(ids []ID, rows []Row, gone []ID) ([]Row, []ID) {
	x.mu.RLock()
	defer x.mu.RUnlock()
	c := &x.c
	var path []byte
	for _, id := range ids {
		if c.flags[id]&flagDead != 0 {
			gone = append(gone, id)
			continue
		}
		path = c.appendPath(path[:0], id)
		rows = append(rows, Row{
			ID: id, Path: string(path), NameLower: string(c.lower(id)),
			Size: c.meta[id].size, MTime: c.meta[id].mtime, IsDir: c.isDir(id),
		})
	}
	return rows, gone
}

// TakeChanges returns the entries that changed since the previous call, oldest
// change first, and forgets about them. A directory comes before its contents.
//
// If renumbered is true the IDs have been reassigned: the list then covers
// every entry, and whatever was saved before must be thrown away.
//
// Neither TakeChanges, Read nor RestoreChanges may run at the same time as
// Compact; the caller that saves is also the one that compacts.
func (x *Index) TakeChanges() (ids []ID, renumbered bool) {
	x.lock()
	defer x.unlock()
	ids, renumbered = x.c.changed, x.renumbered
	for _, id := range ids {
		x.c.flags[id] &^= flagDirty
	}
	x.c.changed, x.renumbered = nil, false
	return ids, renumbered
}

// RestoreChanges undoes TakeChanges after a failed save.
func (x *Index) RestoreChanges(ids []ID, renumbered bool) {
	x.lock()
	defer x.unlock()
	newer := x.c.changed
	for _, id := range newer {
		x.c.flags[id] &^= flagDirty
	}
	x.c.changed = make([]ID, 0, len(ids)+len(newer))
	for _, id := range ids {
		x.c.markChanged(id)
	}
	for _, id := range newer {
		x.c.markChanged(id)
	}
	x.renumbered = x.renumbered || renumbered
}

// NeedsCompact reports whether removed entries take up enough room to be worth
// a Compact and the complete rewrite of the snapshot that follows it.
func (x *Index) NeedsCompact() bool {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.c.dead > 50_000 && x.c.dead > (x.c.files+x.c.folders)/2
}

// Compact drops the slots of removed entries and trims spare capacity. IDs
// change, so the next save has to replace the whole snapshot. Searches are only
// blocked while the new columns are swapped in.
func (x *Index) Compact() {
	x.wmu.Lock()
	defer x.wmu.Unlock()
	old := &x.c // cannot change while wmu is held
	live := old.files + old.folders
	c := newColumns(live+live/16, 0)
	c.arena = make([]byte, 0, len(old.arena))
	c.roots = slices.Clone(old.roots)
	c.dirs = make([]ID, 0, old.folders+old.folders/16)
	c.changed = make([]ID, 0, live)

	remap := make([]ID, len(old.sig))
	for id := ID(1); id < ID(len(old.sig)); id++ {
		if old.flags[id]&flagDead != 0 {
			continue
		}
		m := old.meta[id]
		n := c.add(remap[old.parent[id]], string(old.name(id)), Entry{Size: m.size, MTime: m.mtime, IsDir: old.isDir(id)})
		remap[id] = n
		c.markChanged(n)
	}
	for i := range c.roots {
		c.roots[i].id = remap[c.roots[i].id]
	}

	x.mu.Lock()
	x.c, x.renumbered = c, true
	x.mu.Unlock()
}
