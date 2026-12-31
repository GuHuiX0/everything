package index

// View is a consistent, read-only look at the index. It exists for the search
// engine, which scans the columns directly. A View and the slices it returns
// are only valid inside the function passed to Index.View.
type View struct{ c *columns }

// View calls fn with a view of the index. Writers wait until fn returns.
func (x *Index) View(fn func(v View)) {
	x.mu.RLock()
	defer x.mu.RUnlock()
	fn(View{&x.c})
}

// Len is one more than the highest ID in use.
func (v View) Len() int { return len(v.c.sig) }

// Signatures returns the Signature of every name, indexed by ID.
func (v View) Signatures() []uint64 { return v.c.sig }

// Parents returns the directory of every entry, indexed by ID.
func (v View) Parents() []ID { return v.c.parent }

// Dirs lists all directories so that parents come before their children. Some
// of them may have been removed; check Live.
func (v View) Dirs() []ID { return v.c.dirs }

// Live reports whether the entry still exists.
func (v View) Live(id ID) bool { return v.c.flags[id]&flagDead == 0 }

// IsDir reports whether the entry is a directory.
func (v View) IsDir(id ID) bool { return v.c.isDir(id) }

// Lower returns the lower-case name.
func (v View) Lower(id ID) []byte { return v.c.lower(id) }

// Name returns the name as it is on disk.
func (v View) Name(id ID) []byte { return v.c.name(id) }

// Size returns the size in bytes, 0 for directories.
func (v View) Size(id ID) int64 { return v.c.meta[id].size }

// MTime returns the modification time in Unix nanoseconds.
func (v View) MTime(id ID) int64 { return v.c.meta[id].mtime }

// AppendPath appends the full path to dst.
func (v View) AppendPath(dst []byte, id ID) []byte { return v.c.appendPath(dst, id) }
