// Package search finds and ranks entries of the in-memory index.
//
// A query is answered with two linear passes over flat arrays. The first walks
// the directories, parents first, and notes which words occur in the path of
// each. The second looks at every entry: a word matches if it is in the name -
// ruled out for nearly all entries by one AND on the name's bigram signature -
// or in the path of its directory, which is one lookup in the result of the
// first pass. No path is ever assembled except for the hits that are returned.
package search

import (
	"bytes"
	"cmp"
	"context"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GuHuiX0/everything/internal/fspath"
	"github.com/GuHuiX0/everything/internal/index"
)

// Kind restricts a search to files or directories.
type Kind int

const (
	Any Kind = iota
	Files
	Dirs
)

// Options control a search. The zero value is usable.
type Options struct {
	Limit   int       // maximum number of hits, 100 if zero
	Kind    Kind      // what to look for
	NoFuzzy bool      // do not fall back to fuzzy matching
	Now     time.Time // reference for the recency boost, time.Now() if zero
}

// Hit is one search result.
type Hit struct {
	Path  string    `json:"path"`
	Name  string    `json:"name"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
	IsDir bool      `json:"is_dir"`
	Score int       `json:"score"`
}

// Result is the answer to a query: the best hits, best first.
type Result struct {
	Hits  []Hit `json:"hits"`
	Total int   `json:"total"` // number of matching entries, including those not returned
	// Fuzzy is set if nothing contained the words as typed and the hits only
	// have their characters in the right order.
	Fuzzy bool          `json:"fuzzy"`
	Took  time.Duration `json:"took_ns"`
}

// chunk is how many entries a worker takes on at a time. A variable for tests.
var chunk = 1 << 15

// Run answers a query. An empty query matches everything and so lists the most
// recently modified entries. The only error is that of a cancelled context.
func Run(ctx context.Context, x *index.Index, q Query, opt Options) (Result, error) {
	start := time.Now()
	if opt.Limit <= 0 {
		opt.Limit = 100
	}
	if opt.Now.IsZero() {
		opt.Now = start
	}
	res := Result{Hits: []Hit{}}
	x.View(func(v index.View) {
		s := newSearcher(v, q, opt)
		defer s.release()
		s.matchDirs()
		top, total := s.scan(ctx, false)
		if total == 0 && !opt.NoFuzzy && slices.ContainsFunc(q.tokens, func(t token) bool { return t.chars != nil }) {
			top, total = s.scan(ctx, true)
			res.Fuzzy = total > 0
		}
		res.Total = total
		for _, c := range top {
			res.Hits = append(res.Hits, Hit{
				Path:  string(v.AppendPath(nil, c.id)),
				Name:  string(v.Name(c.id)),
				Size:  v.Size(c.id),
				MTime: time.Unix(0, v.MTime(c.id)),
				IsDir: v.IsDir(c.id),
				Score: int(c.score),
			})
		}
	})
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	// Among equals prefer what is higher up in the tree, then alphabetically.
	slices.SortStableFunc(res.Hits, func(a, b Hit) int {
		return cmp.Or(
			cmp.Compare(b.Score, a.Score),
			cmp.Compare(strings.Count(a.Path, string(fspath.Sep)), strings.Count(b.Path, string(fspath.Sep))),
			cmp.Compare(a.Path, b.Path),
		)
	})
	res.Took = time.Since(start)
	return res, nil
}

type searcher struct {
	view   index.View
	sig    []uint64
	parent []index.ID
	opt    Options
	now    int64
	tokens []token
	whole  []byte

	*scratch

	// Roots have no parent entry to look up. This is what their place in the
	// file system contributes.
	rootMasks map[index.ID]pathMasks
}

// pathMasks describe the path of a directory. Bit t stands for token t.
type pathMasks struct {
	in    uint32 // the token occurs in the path
	ready uint32 // the path ends with the head of a path token
}

// scratch is the working memory of a query, 4 to 8 bytes per entry.
type scratch struct {
	in, ready []uint32   // pathMasks of every directory, indexed by ID
	states    [][]uint32 // for each path token and directory: which prefixes of head the path ends with
}

var scratchPool = sync.Pool{New: func() any { return new(scratch) }}

// grow returns s with room for n elements and undefined contents.
func grow(s []uint32, n int) []uint32 {
	if cap(s) < n {
		return make([]uint32, n+n/8)[:n]
	}
	return s[:n]
}

func newSearcher(v index.View, q Query, opt Options) *searcher {
	s := &searcher{
		view: v, sig: v.Signatures(), parent: v.Parents(),
		opt: opt, now: opt.Now.UnixNano(),
		tokens: q.tokens, whole: q.whole,
		scratch: scratchPool.Get().(*scratch),
	}
	n := v.Len()
	s.in, s.ready = grow(s.in, n), grow(s.ready, n)
	pathTokens := 0
	for _, t := range q.tokens {
		if t.head != nil {
			pathTokens++
		}
	}
	for len(s.states) < pathTokens {
		s.states = append(s.states, nil)
	}
	for i := range pathTokens {
		s.states[i] = grow(s.states[i], n)
	}
	return s
}

func (s *searcher) release() { scratchPool.Put(s.scratch) }

// matchDirs fills in and ready for every live directory. Parents have smaller
// IDs than their children, so one pass in ID order is enough.
func (s *searcher) matchDirs() {
	if len(s.tokens) == 0 {
		clear(s.in)
		return
	}
	s.in[0], s.ready[0] = 0, 0
	for i := range s.states {
		if len(s.states[i]) > 0 {
			s.states[i][0] = 0
		}
	}
	s.rootMasks = make(map[index.ID]pathMasks)
	for _, d := range s.view.Dirs() {
		if !s.view.Live(d) {
			continue
		}
		p := s.parent[d]
		if p == 0 {
			s.matchRoot(d)
			continue
		}
		s.matchComponent(d, p, s.sig[d], s.view.Lower(d))
	}
}

// matchComponent derives the masks of directory d, called name, from those of
// its parent p.
func (s *searcher) matchComponent(d, p index.ID, sig uint64, name []byte) {
	in, ready := s.in[p], uint32(0)
	pathToken := 0
	for i := range s.tokens {
		t, bit := &s.tokens[i], uint32(1)<<i
		if t.head == nil {
			if in&bit == 0 && sig&t.mask == t.mask && bytes.Contains(name, t.text) {
				in |= bit
			}
			continue
		}
		if s.ready[p]&bit != 0 && bytes.HasPrefix(name, t.text) {
			in |= bit
		}
		// Bit j of the state means that the path ends with head[0]\...\head[j].
		states := s.states[pathToken]
		pathToken++
		prev, state := states[p], uint32(0)
		if bytes.HasSuffix(name, t.head[0]) {
			state = 1
		}
		for j := 1; j < len(t.head); j++ {
			if prev&(1<<(j-1)) != 0 && bytes.Equal(name, t.head[j]) {
				state |= 1 << j
			}
		}
		if state&(1<<(len(t.head)-1)) != 0 {
			ready |= bit
		}
		states[d] = state
	}
	s.in[d], s.ready[d] = in, ready
}

// matchRoot does the same for a root, whose path has several components. Slot 0
// serves as the parent of each while going through them.
func (s *searcher) matchRoot(d index.ID) {
	path := string(s.view.AppendPath(nil, d))
	low := index.AppendLower(nil, strings.TrimSuffix(path, string(fspath.Sep)))
	parts := bytes.Split(low, []byte{fspath.Sep})
	for _, name := range parts[:len(parts)-1] {
		s.matchComponent(0, 0, index.Signature(name), name)
	}
	s.rootMasks[d] = pathMasks{s.in[0], s.ready[0]}
	name := parts[len(parts)-1]
	s.matchComponent(d, 0, index.Signature(name), name)

	s.in[0], s.ready[0] = 0, 0
	for i := range s.states {
		if len(s.states[i]) > 0 {
			s.states[i][0] = 0
		}
	}
}

// scan matches all entries, in parallel if there are many, and returns the best
// opt.Limit of them and the number of matches.
func (s *searcher) scan(ctx context.Context, fuzzy bool) ([]candidate, int) {
	n := s.view.Len()
	chunks := (n + chunk - 1) / chunk
	workers := max(1, min(chunks, runtime.GOMAXPROCS(0), 8))
	tops := make([]topK, workers)
	var next, total atomic.Int64
	work := func(top *topK) {
		top.limit = s.opt.Limit
		for ctx.Err() == nil {
			c := int(next.Add(1)) - 1
			if c >= chunks {
				return
			}
			lo, hi := index.ID(max(1, c*chunk)), index.ID(min(n, (c+1)*chunk))
			total.Add(int64(s.scanRange(lo, hi, fuzzy, top)))
		}
	}
	var wg sync.WaitGroup
	for i := 1; i < workers; i++ {
		wg.Go(func() { work(&tops[i]) })
	}
	work(&tops[0])
	wg.Wait()

	best := tops[0].items
	for _, t := range tops[1:] {
		best = append(best, t.items...)
	}
	slices.SortFunc(best, func(a, b candidate) int {
		if a.worse(b) {
			return 1
		}
		return -1
	})
	return best[:min(len(best), s.opt.Limit)], int(total.Load())
}

func (s *searcher) scanRange(lo, hi index.ID, fuzzy bool, top *topK) (n int) {
	sig, parent, in := s.sig, s.parent, s.in
	var mask uint64
	if len(s.tokens) > 0 && !fuzzy {
		mask = s.tokens[0].mask
	}
	for id := lo; id < hi; id++ {
		// This line is where the time goes. It rejects an entry unless the
		// first token may be in its name or is known to be in its path. Roots
		// are let through, their path is not in the table.
		if p := parent[id]; sig[id]&mask != mask && in[p]&1 == 0 && p != 0 {
			continue
		}
		if !s.view.Live(id) || s.opt.Kind != Any && s.view.IsDir(id) != (s.opt.Kind == Dirs) {
			continue
		}
		if score, ok := s.score(id, fuzzy); ok {
			n++
			top.add(candidate{id, score})
		}
	}
	return n
}

// score rates an entry. It reports false if a token does not match.
//
// The quality of the match always decides first: its sum over all tokens is
// weighted so that a difference of 10 outweighs the largest possible bonus.
// Entries that match equally well are ordered by the bonus, made up of how
// recently they were modified (up to 600) and how much of the name was typed
// (up to 399).
func (s *searcher) score(id index.ID, fuzzy bool) (int32, bool) {
	p := s.parent[id]
	path := pathMasks{s.in[p], s.ready[p]}
	if p == 0 {
		path = s.rootMasks[id]
	}
	sig := s.sig[id]
	for i := range s.tokens { // cheap test for all tokens first
		if !fuzzy && sig&s.tokens[i].mask != s.tokens[i].mask && path.in&(1<<i) == 0 {
			return 0, false
		}
	}

	name := s.view.Lower(id)
	sum, typed := 0, 0
	for i := range s.tokens {
		t, bit := &s.tokens[i], uint32(1)<<i
		q := 0
		switch {
		case t.head == nil:
			if sig&t.mask == t.mask {
				q = quality(name, t.text)
			}
		case path.ready&bit != 0 && len(t.text) > 0 && bytes.HasPrefix(name, t.text):
			q = prefixQuality(name, t.text)
		case path.ready&bit != 0 && len(t.text) == 0:
			q = qualityPath // "dir\" matches whatever is in dir
		}
		if q > qualityPath {
			typed += len(t.text)
		}
		if q == 0 && path.in&bit != 0 {
			q = qualityPath
		}
		if q == 0 && fuzzy && t.chars != nil {
			q = fuzzyQuality(name, t.chars)
		}
		if q == 0 {
			return 0, false
		}
		sum += q
	}
	if s.whole != nil && bytes.HasPrefix(name, s.whole) {
		sum = len(s.tokens) * prefixQuality(name, s.whole)
	}
	bonus := s.recency(s.view.MTime(id)) + 399*int64(min(typed, len(name)))/int64(len(name))
	return int32(sum*100) + int32(bonus), true
}

// recency maps a modification time to 600 (now) down to 0 (long ago): half of it
// is left after two weeks, a tenth after four months.
func (s *searcher) recency(mtime int64) int64 {
	const half = int64(14 * 24 * time.Hour)
	const slack = int64(24 * time.Hour) // clocks differ
	if mtime <= 0 || mtime > s.now+slack {
		return 0 // no usable time stamp
	}
	return 600 * half / (half + max(0, s.now-mtime))
}

type candidate struct {
	id    index.ID
	score int32
}

// worse orders candidates. Older entries win ties, which keeps results stable.
func (a candidate) worse(b candidate) bool {
	return a.score < b.score || a.score == b.score && a.id > b.id
}

// topK keeps the best limit candidates in a heap with the worst on top.
type topK struct {
	limit int
	items []candidate
}

func (t *topK) add(c candidate) {
	h := t.items
	if len(h) < t.limit {
		h = append(h, c)
		t.items = h
		for i := len(h) - 1; i > 0; {
			up := (i - 1) / 2
			if !h[i].worse(h[up]) {
				break
			}
			h[i], h[up] = h[up], h[i]
			i = up
		}
		return
	}
	if !h[0].worse(c) {
		return
	}
	h[0] = c
	for i := 0; ; {
		w := 2*i + 1
		if w >= len(h) {
			return
		}
		if w+1 < len(h) && h[w+1].worse(h[w]) {
			w++
		}
		if !h[w].worse(h[i]) {
			return
		}
		h[i], h[w] = h[w], h[i]
		i = w
	}
}
