package index

import (
	"bytes"
	"hash/maphash"
	"math"
	"unicode"
	"unicode/utf8"

	"github.com/GuHuiX0/everything/internal/fspath"
)

// ID identifies an entry. IDs start at 1, are dense, and are never reused, so a
// directory always has a smaller ID than everything inside it. The snapshot
// uses the same numbers as its primary key. 0 means "no entry".
type ID = uint32

const (
	flagDir   = 1 << iota // the entry is a directory
	flagDead              // the entry was removed; its slot stays unused
	flagDirty             // changed since the last TakeChanges
	flagSeen              // scratch bit for SyncDir
)

// columns holds every entry in flat slices indexed by ID.
//
// No slice element contains a pointer, so the garbage collector never looks
// inside them: a collection costs the same for a thousand files as for a
// million. The columns are separate slices rather than one slice of structs so
// that the first pass of a search only pulls sig and parent through the CPU
// cache (12 bytes per file).
type columns struct {
	sig    []uint64 // Signature of the lower-case name
	parent []ID     // containing directory, 0 for a root
	flags  []uint8
	off    []uint32 // where the lower-case name starts in arena
	size   []nameSize
	meta   []meta
	link   []link

	// arena holds the names back to back: the lower-case form, followed by the
	// original only if it differs.
	arena []byte

	// slots is an open-addressing hash table from (parent, lower-case name) to
	// ID. It stores nothing but IDs and compares against the columns.
	slots []ID
	used  int // slots that are not empty, tombstones included

	dirs    []ID // every directory, ascending, removed ones included
	roots   []root
	changed []ID // entries with flagDirty set, in the order they changed

	files, folders, dead int // number of live files and directories, removed entries
}

type nameSize struct{ lower, orig uint16 }

type meta struct{ size, mtime int64 }

// link threads the children of a directory into a doubly linked list.
type link struct{ child, next, prev ID }

// root is a configured top-level directory. Its entry is named after the last
// path component; path is the whole thing.
type root struct {
	id   ID // 0 until the entry exists
	path string
}

const tombstone = ^ID(0)

var seed = maphash.MakeSeed()

func newColumns(entries, arena int) columns {
	n := entries + 1 // slot 0 is reserved
	c := columns{
		sig:    make([]uint64, 1, n),
		parent: make([]ID, 1, n),
		flags:  make([]uint8, 1, n),
		off:    make([]uint32, 1, n),
		size:   make([]nameSize, 1, n),
		meta:   make([]meta, 1, n),
		link:   make([]link, 1, n),
		arena:  make([]byte, 0, arena),
	}
	c.flags[0] = flagDead
	c.resizeTable(entries)
	return c
}

// lower returns the lower-case name of an entry. It must not be modified.
func (c *columns) lower(id ID) []byte {
	o := c.off[id]
	return c.arena[o : o+uint32(c.size[id].lower)]
}

// name returns the name as it is on disk. It must not be modified.
func (c *columns) name(id ID) []byte {
	o, s := c.off[id], c.size[id]
	if s.orig == 0 { // same as the lower-case form
		return c.arena[o : o+uint32(s.lower)]
	}
	o += uint32(s.lower)
	return c.arena[o : o+uint32(s.orig)]
}

func (c *columns) isDir(id ID) bool { return c.flags[id]&flagDir != 0 }

func (c *columns) rootPath(id ID) string {
	for i := range c.roots {
		if c.roots[i].id == id {
			return c.roots[i].path
		}
	}
	return ""
}

// appendPath appends the full path of an entry to dst.
func (c *columns) appendPath(dst []byte, id ID) []byte {
	p := c.parent[id]
	if p == 0 {
		return append(dst, c.rootPath(id)...)
	}
	dst = c.appendPath(dst, p)
	if n := len(dst); n == 0 || dst[n-1] != fspath.Sep {
		dst = append(dst, fspath.Sep)
	}
	return append(dst, c.name(id)...)
}

// add creates an entry and returns its ID, or 0 if the index is full (4 GiB of
// names) or the name is unusable.
func (c *columns) add(parent ID, name string, e Entry) ID {
	if name == "" || len(name) > math.MaxUint16/2 || uint64(len(c.arena))+4*uint64(len(name)) > math.MaxUint32 {
		return 0
	}
	off := len(c.arena)
	c.arena = AppendLower(c.arena, name)
	size := nameSize{lower: uint16(len(c.arena) - off)}
	if string(c.arena[off:]) != name {
		size.orig = uint16(len(name))
		c.arena = append(c.arena, name...)
	}

	id := ID(len(c.sig))
	c.sig = append(c.sig, Signature(c.arena[off:off+int(size.lower)]))
	c.parent = append(c.parent, parent)
	c.flags = append(c.flags, 0)
	c.off = append(c.off, uint32(off))
	c.size = append(c.size, size)
	c.meta = append(c.meta, meta{e.Size, e.MTime})
	c.link = append(c.link, link{})
	if e.IsDir {
		c.flags[id] = flagDir
		c.dirs = append(c.dirs, id)
		c.folders++
	} else {
		c.files++
	}
	if parent != 0 {
		c.linkChild(parent, id)
		c.insert(id)
	}
	return id
}

// skip burns IDs up to and including id, so that the next entry gets id+1.
func (c *columns) skip(id ID) {
	for ID(len(c.sig)) <= id {
		c.sig = append(c.sig, 0)
		c.parent = append(c.parent, 0)
		c.flags = append(c.flags, flagDead)
		c.off = append(c.off, 0)
		c.size = append(c.size, nameSize{})
		c.meta = append(c.meta, meta{})
		c.link = append(c.link, link{})
		c.dead++
	}
}

func (c *columns) linkChild(parent, id ID) {
	first := c.link[parent].child
	c.link[id].next = first
	if first != 0 {
		c.link[first].prev = id
	}
	c.link[parent].child = id
}

func (c *columns) unlinkChild(id ID) {
	l := c.link[id]
	if l.prev != 0 {
		c.link[l.prev].next = l.next
	} else if p := c.parent[id]; p != 0 {
		c.link[p].child = l.next
	}
	if l.next != 0 {
		c.link[l.next].prev = l.prev
	}
}

// remove deletes an entry and everything below it and returns how many entries
// that were. The paths of removed directories are appended to gone.
func (c *columns) remove(id ID, gone *[]string) int {
	c.unlinkChild(id)
	n := 0
	var buf [64]ID
	stack := append(buf[:0], id)
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if c.isDir(id) {
			*gone = append(*gone, string(c.appendPath(nil, id)))
			for ch := c.link[id].child; ch != 0; ch = c.link[ch].next {
				stack = append(stack, ch)
			}
			c.folders--
		} else {
			c.files--
		}
		c.deleteSlot(id)
		c.flags[id] = c.flags[id]&^flagSeen | flagDead
		c.markChanged(id)
		n++
	}
	c.dead += n
	return n
}

// update stores new metadata and reports whether anything was different.
func (c *columns) update(id ID, e Entry) bool {
	m := meta{e.Size, e.MTime}
	if c.meta[id] == m {
		return false
	}
	c.meta[id] = m
	c.markChanged(id)
	return true
}

func (c *columns) markChanged(id ID) {
	if c.flags[id]&flagDirty == 0 {
		c.flags[id] |= flagDirty
		c.changed = append(c.changed, id)
	}
}

// --- lookup ---------------------------------------------------------------

func hash(parent ID, lower []byte) uint64 {
	return maphash.Bytes(seed, lower) ^ uint64(parent)*0x9E3779B97F4A7C15
}

// lookup finds the child of parent called name. folded is a child whose name
// differs only in case, if there is no exact one.
func (c *columns) lookup(parent ID, name string) (exact, folded ID) {
	var buf [256]byte
	low := AppendLower(buf[:0], name)
	mask := uint64(len(c.slots) - 1)
	for i := hash(parent, low) & mask; c.slots[i] != 0; i = (i + 1) & mask {
		id := c.slots[i]
		if id == tombstone || c.parent[id] != parent || !bytes.Equal(c.lower(id), low) {
			continue
		}
		if string(c.name(id)) == name {
			return id, 0
		}
		folded = id
	}
	return 0, folded
}

// child is lookup with the case rules of the file system.
func (c *columns) child(parent ID, name string) ID {
	exact, folded := c.lookup(parent, name)
	if exact == 0 && fspath.FoldCase {
		return folded
	}
	return exact
}

// find returns the entry for a full path, or 0.
func (c *columns) find(path string) ID {
	for _, r := range c.roots {
		rel, ok := fspath.Rel(r.path, path)
		if !ok || r.id == 0 {
			continue
		}
		id := r.id
		for rel != "" && id != 0 {
			name := rel
			if i := indexSep(rel); i >= 0 {
				name, rel = rel[:i], rel[i+1:]
			} else {
				rel = ""
			}
			id = c.child(id, name)
		}
		return id
	}
	return 0
}

func indexSep(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == fspath.Sep {
			return i
		}
	}
	return -1
}

func (c *columns) insert(id ID) {
	if (c.used+1)*4 > len(c.slots)*3 {
		c.resizeTable(c.files + c.folders)
		return // resizing inserts every linked entry, this one included
	}
	mask := uint64(len(c.slots) - 1)
	i := hash(c.parent[id], c.lower(id)) & mask
	for c.slots[i] != 0 && c.slots[i] != tombstone {
		i = (i + 1) & mask
	}
	if c.slots[i] == 0 {
		c.used++
	}
	c.slots[i] = id
}

func (c *columns) deleteSlot(id ID) {
	mask := uint64(len(c.slots) - 1)
	for i := hash(c.parent[id], c.lower(id)) & mask; c.slots[i] != 0; i = (i + 1) & mask {
		if c.slots[i] == id {
			c.slots[i] = tombstone
			return
		}
	}
}

// resizeTable rebuilds the hash table for n entries plus room to grow.
func (c *columns) resizeTable(n int) {
	size := 64
	for size < n*2 {
		size *= 2
	}
	c.slots = make([]ID, size)
	c.used = 0
	for id := ID(1); id < ID(len(c.sig)); id++ {
		if c.flags[id]&flagDead == 0 && c.parent[id] != 0 {
			c.insert(id)
		}
	}
}

// --- names ----------------------------------------------------------------

// Signature is a 64-bit Bloom filter over the bigrams of a lower-case name. If
// sub occurs in s, every bit of Signature(sub) is set in Signature(s), so a
// single AND rules out nearly all entries without reading their names. It plays
// the part of a trigram index at 8 bytes per file and with nothing to maintain.
func Signature(s []byte) uint64 {
	var sig uint64
	for i := 1; i < len(s); i++ {
		h := (uint32(s[i-1])<<8 | uint32(s[i])) * 0x9E3779B1
		sig |= 1 << (h >> 26)
	}
	return sig
}

// AppendLower appends the lower-case form of s to dst. Bytes that are not valid
// UTF-8 are kept as they are.
func AppendLower(dst []byte, s string) []byte {
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if 'A' <= b && b <= 'Z' {
				b += 'a' - 'A'
			}
			dst = append(dst, b)
			i++
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && n == 1 {
			dst = append(dst, b)
		} else {
			dst = utf8.AppendRune(dst, unicode.ToLower(r))
		}
		i += n
	}
	return dst
}
