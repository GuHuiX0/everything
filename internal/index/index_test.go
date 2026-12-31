package index

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/GuHuiX0/everything/internal/fspath"
)

// base is an absolute directory in native syntax.
func base() string {
	if fspath.Sep == '\\' {
		return `C:\root`
	}
	return "/root"
}

func at(parts ...string) string { return filepath.Join(append([]string{base()}, parts...)...) }

func file(name string, size int64) Entry { return Entry{Name: name, Size: size, MTime: size * 10} }
func dir(name string, mtime int64) Entry { return Entry{Name: name, MTime: mtime, IsDir: true} }

func newTest() *Index {
	x := New([]string{base()})
	x.AddRoots()
	return x
}

// dump lists every live entry as path -> entry.
func dump(x *Index) map[string]Entry {
	out := map[string]Entry{}
	x.View(func(v View) {
		for id := ID(1); id < ID(v.Len()); id++ {
			if v.Live(id) {
				out[string(v.AppendPath(nil, id))] = Entry{Name: string(v.Name(id)), Size: v.Size(id), MTime: v.MTime(id), IsDir: v.IsDir(id)}
			}
		}
	})
	return out
}

func paths(x *Index) []string {
	var out []string
	for p := range dump(x) {
		out = append(out, strings.TrimPrefix(strings.TrimPrefix(p, base()), string(fspath.Sep)))
	}
	sort.Strings(out)
	return out
}

func TestSyncDir(t *testing.T) {
	x := newTest()
	res, ok := x.SyncDir(base(), 0, []Entry{dir("Sub", 1), file("a.txt", 1), file("B.TXT", 2)})
	if !ok || res.Added != 3 || !reflect.DeepEqual(res.NewDirs, []string{"Sub"}) {
		t.Fatalf("first sync: %+v, %v", res, ok)
	}
	x.SyncDir(at("Sub"), 1, []Entry{dir("deep", 1), file("c", 3)})
	x.SyncDir(at("Sub", "deep"), 0, []Entry{file("d", 4)})
	want := []string{"", "B.TXT", "Sub", filepath.Join("Sub", "c"), filepath.Join("Sub", "deep"), filepath.Join("Sub", "deep", "d"), "a.txt"}
	if got := paths(x); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Nothing changed: nothing to report, nothing to save.
	x.TakeChanges()
	res, _ = x.SyncDir(base(), 0, []Entry{file("B.TXT", 2), dir("Sub", 1), file("a.txt", 1)})
	if res.Added+res.Updated+res.Removed != 0 || len(res.NewDirs) != 0 || x.Stats().Unsaved != 0 {
		t.Fatalf("no-op sync: %+v, unsaved %d", res, x.Stats().Unsaved)
	}

	// The directory itself changed.
	res, _ = x.SyncDir(base(), 7, []Entry{file("B.TXT", 2), dir("Sub", 1), file("a.txt", 1)})
	if res.Added+res.Updated+res.Removed != 0 || x.Stats().Unsaved != 1 || dump(x)[base()].MTime != 7 {
		t.Fatalf("new time: %+v, unsaved %d, %+v", res, x.Stats().Unsaved, dump(x)[base()])
	}

	// One changed file, a touched directory, and one removal.
	res, _ = x.SyncDir(base(), 0, []Entry{file("B.TXT", 9), dir("Sub", 2)})
	if res.Updated != 2 || res.Removed != 1 || res.NewDirs != nil {
		t.Fatalf("update: %+v", res)
	}
	// Removing a directory takes everything below it along.
	res, _ = x.SyncDir(base(), 0, []Entry{file("B.TXT", 9)})
	sort.Strings(res.RemovedDirs)
	if res.Removed != 4 || !reflect.DeepEqual(res.RemovedDirs, []string{at("Sub"), at("Sub", "deep")}) {
		t.Fatalf("remove tree: %+v", res)
	}
	if got := paths(x); !reflect.DeepEqual(got, []string{"", "B.TXT"}) {
		t.Fatalf("left over: %q", got)
	}
	if _, ok := x.SyncDir(at("Sub"), 0, nil); ok {
		t.Error("SyncDir on a removed directory reported success")
	}
}

func TestSyncDirReplacesFileByDirectory(t *testing.T) {
	x := newTest()
	x.SyncDir(base(), 0, []Entry{dir("x", 1)})
	x.SyncDir(at("x"), 0, []Entry{file("inside", 1)})
	res, _ := x.SyncDir(base(), 0, []Entry{file("x", 5)})
	if res.Added != 1 || res.Removed != 2 || dump(x)[at("x")].IsDir {
		t.Fatalf("directory -> file: %+v %v", res, paths(x))
	}
	res, _ = x.SyncDir(base(), 0, []Entry{dir("x", 7)})
	if res.Added != 1 || res.Removed != 1 || !dump(x)[at("x")].IsDir {
		t.Fatalf("file -> directory: %+v %v", res, paths(x))
	}
}

func TestCaseOnlyRename(t *testing.T) {
	x := newTest()
	x.SyncDir(base(), 0, []Entry{dir("Docs", 1)})
	x.SyncDir(at("Docs"), 0, []Entry{file("f", 1)})
	res, _ := x.SyncDir(base(), 0, []Entry{dir("docs", 1)})
	// The directory has to be scanned again under its new name.
	if !reflect.DeepEqual(res.NewDirs, []string{"docs"}) || !reflect.DeepEqual(res.RemovedDirs, []string{at("Docs")}) {
		t.Fatalf("%+v", res)
	}
	if got := paths(x); !reflect.DeepEqual(got, []string{"", "docs"}) {
		t.Fatalf("%q", got)
	}

	got, _ := x.Upsert(at("DOCS"), dir("DOCS", 2))
	if want := map[bool]UpsertResult{true: CaseConflict, false: Added}[fspath.FoldCase]; got != want {
		t.Errorf("Upsert with different case = %v, want %v", got, want)
	}
}

func TestUpsertRemove(t *testing.T) {
	x := newTest()
	steps := []struct {
		path string
		e    Entry
		want UpsertResult
	}{
		{at("d"), dir("d", 1), Added},
		{at("d"), dir("d", 1), Unchanged},
		{at("d", "f"), file("f", 1), Added},
		{at("d", "f"), file("f", 2), Updated},
		{at("missing", "f"), file("f", 2), NoParent},
		{at("d", "f", "g"), file("g", 2), NoParent}, // a file has no children
		{base(), dir("", 5), Updated},
	}
	for _, s := range steps {
		if got, _ := x.Upsert(s.path, s.e); got != s.want {
			t.Errorf("Upsert(%s) = %v, want %v", s.path, got, s.want)
		}
	}
	if got, gone := x.Upsert(at("d"), file("d", 1)); got != Added || !reflect.DeepEqual(gone, []string{at("d")}) {
		t.Errorf("replacing a directory = %v, %q", got, gone)
	}
	if n, _ := x.Remove(at("nope")); n != 0 {
		t.Errorf("removed %d entries for an unknown path", n)
	}
	if n, _ := x.Remove(base()); n != 0 {
		t.Error("a root was removed")
	}
	if n, _ := x.Remove(at("d")); n != 1 {
		t.Errorf("Remove = %d", n)
	}
	if s := x.Stats(); s.Files != 0 || s.Dirs != 1 {
		t.Errorf("stats %+v", s)
	}
}

func TestNames(t *testing.T) {
	x := newTest()
	names := []string{"plain", "MiXeD", "ÄÖÜ.Txt", "年度报告.docx", "Ⱥ", "\u212Aelvin", "bad\xffutf8\xfeX", strings.Repeat("Ü", 300)}
	var es []Entry
	for i, n := range names {
		es = append(es, file(n, int64(i)))
	}
	x.SyncDir(base(), 0, es)
	got := dump(x)
	for i, n := range names {
		if e, ok := got[at(n)]; !ok || e.Name != n || e.Size != int64(i) {
			t.Errorf("%q: %+v, %v", n, e, ok)
		}
	}
	if res, _ := x.SyncDir(base(), 0, es); res.Added+res.Removed+res.Updated != 0 {
		t.Errorf("names are not stable: %+v", res)
	}
	x.View(func(v View) {
		for id := ID(1); id < ID(v.Len()); id++ {
			if want := AppendLower(nil, string(v.Name(id))); string(v.Lower(id)) != string(want) {
				t.Errorf("Lower = %q, want %q", v.Lower(id), want)
			}
		}
	})
}

func TestSignatureHasNoFalseNegatives(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for range 20000 {
		s := make([]byte, 1+r.Intn(40))
		for i := range s {
			s[i] = byte(r.Intn(256))
		}
		a := r.Intn(len(s))
		b := a + r.Intn(len(s)-a) + 1
		if m := Signature(s[a:b]); Signature(s)&m != m {
			t.Fatalf("%q in %q", s[a:b], s)
		}
	}
}

// reload saves an index the way the store does and loads it into a new one.
func reload(x *Index, saved map[ID]Row) *Index {
	ids, renumbered := x.TakeChanges()
	if renumbered {
		clear(saved)
	}
	rows, gone := x.Read(ids, nil, nil)
	for _, r := range rows {
		saved[r.ID] = r
	}
	for _, id := range gone {
		delete(saved, id)
	}
	all := make([]Row, 0, len(saved))
	for _, r := range saved {
		all = append(all, r)
	}
	slices.SortFunc(all, func(a, b Row) int { return int(a.ID) - int(b.ID) })
	y := New([]string{base()})
	l := y.NewLoader(len(all))
	for len(all) > 0 {
		n := min(3, len(all))
		l.Add(all[:n])
		all = all[n:]
	}
	y.AddRoots()
	return y
}

// TestRandomOperations runs the index against a plain map with the same
// operations, and checks that saving, loading and compacting lose nothing.
func TestRandomOperations(t *testing.T) {
	for seed := range int64(40) {
		r := rand.New(rand.NewSource(seed))
		x := newTest()
		model := map[string]Entry{base(): {Name: "root", IsDir: true}}
		saved := map[ID]Row{}

		dirs := func() []string {
			var out []string
			for p, e := range model {
				if e.IsDir {
					out = append(out, p)
				}
			}
			sort.Strings(out)
			return out
		}
		drop := func(path string) {
			for p := range model {
				if _, ok := fspath.Rel(path, p); ok {
					delete(model, p)
				}
			}
		}
		randEntry := func() Entry {
			e := Entry{Name: fmt.Sprintf("%c%d", "abcde"[r.Intn(5)], r.Intn(6)), MTime: int64(r.Intn(3)), IsDir: r.Intn(3) == 0}
			if !e.IsDir {
				e.Size = int64(r.Intn(3))
			}
			return e
		}

		for step := range 400 {
			ds := dirs()
			d := ds[r.Intn(len(ds))]
			switch op := r.Intn(10); {
			case op < 4: // a listing
				seen := map[string]bool{}
				var es []Entry
				for range r.Intn(8) {
					if e := randEntry(); !seen[e.Name] {
						seen[e.Name] = true
						es = append(es, e)
					}
				}
				for p := range model {
					if parent, name := fspath.Split(p); parent == d && p != base() && !seen[name] {
						drop(p)
					}
				}
				for _, e := range es {
					p := fspath.Join(d, e.Name)
					if old, ok := model[p]; ok && old.IsDir != e.IsDir {
						drop(p)
					}
					model[p] = e
				}
				self := model[d]
				self.MTime = int64(r.Intn(3))
				model[d] = self
				if _, ok := x.SyncDir(d, self.MTime, es); !ok {
					t.Fatalf("seed %d step %d: %s unknown", seed, step, d)
				}
			case op < 7:
				e := randEntry()
				p := fspath.Join(d, e.Name)
				if old, ok := model[p]; ok && old.IsDir != e.IsDir {
					drop(p)
				}
				model[p] = e
				x.Upsert(p, e)
			case op < 8 && d != base():
				drop(d)
				x.Remove(d)
			case op == 8 && r.Intn(5) == 0:
				x.Compact()
			case op == 9 && r.Intn(5) == 0:
				x = reload(x, saved)
			}
			if got := dump(x); !reflect.DeepEqual(got, model) {
				t.Fatalf("seed %d step %d:\n got %v\nwant %v", seed, step, got, model)
			}
		}
		st := x.Stats()
		if st.Files+st.Dirs != len(model) {
			t.Fatalf("seed %d: stats %+v, want %d entries", seed, st, len(model))
		}
	}
}

func TestFailedSaveIsNotLost(t *testing.T) {
	x := newTest()
	x.SyncDir(base(), 0, []Entry{file("a", 1), file("b", 1)})
	ids, _ := x.TakeChanges()
	x.Upsert(at("a"), file("a", 2))
	x.Upsert(at("c"), file("c", 1))
	x.RestoreChanges(ids, true)
	again, renumbered := x.TakeChanges()
	rows, _ := x.Read(again, nil, nil)
	if len(rows) != 4 || !renumbered {
		t.Fatalf("%d rows, renumbered %v", len(rows), renumbered)
	}
	if ids, _ := x.TakeChanges(); len(ids) != 0 {
		t.Fatalf("%d changes left", len(ids))
	}
}

func TestLoadDropsRowsWithoutAPlace(t *testing.T) {
	x := New([]string{at("keep")})
	l := x.NewLoader(5)
	l.Add([]Row{
		{ID: 1, Path: base(), IsDir: true}, // an old, wider root
		{ID: 2, Path: at("keep"), IsDir: true, MTime: 7},
		{ID: 3, Path: at("other"), Size: 1},
		{ID: 6, Path: at("keep", "f"), Size: 2},
		{ID: 7, Path: at("keep", "gone", "g"), Size: 2}, // directory missing
		{ID: 8, Path: at("keep", "f"), Size: 3},         // duplicate
	})
	x.AddRoots()
	want := map[string]Entry{at("keep"): {Name: "keep", IsDir: true, MTime: 7}, at("keep", "f"): {Name: "f", Size: 2}}
	if got := dump(x); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	ids, _ := x.TakeChanges()
	rows, gone := x.Read(ids, nil, nil)
	if len(rows) != 0 || !reflect.DeepEqual(gone, []ID{1, 3, 7, 8}) {
		t.Fatalf("to save: %v, to delete: %v", rows, gone)
	}
}

func BenchmarkSyncDirUnchanged(b *testing.B) {
	x := newTest()
	var es []Entry
	for i := range 20 {
		es = append(es, file(fmt.Sprintf("Some File Name %d.docx", i), 1))
	}
	x.SyncDir(base(), 0, es)
	b.ReportAllocs()
	for b.Loop() {
		x.SyncDir(base(), 0, es)
	}
}
