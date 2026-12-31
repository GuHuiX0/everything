package search

import (
	"cmp"
	"context"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GuHuiX0/everything/internal/fspath"
	"github.com/GuHuiX0/everything/internal/index"
)

var now = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func base() string {
	if fspath.Sep == '\\' {
		return `C:\Users\Kim`
	}
	return "/home/Kim"
}

// build makes an index from slash-separated paths below base; a trailing slash
// marks a directory. ages maps paths to their age, the default is ten years.
func build(t testing.TB, paths []string, ages map[string]time.Duration) *index.Index {
	t.Helper()
	x := index.New([]string{base()})
	x.AddRoots()
	var add func(path string, isDir bool)
	add = func(path string, isDir bool) {
		if parent, _ := fspath.Split(path); !x.HasDir(parent) {
			add(parent, true)
		}
		age := 10 * 365 * 24 * time.Hour
		if rel, ok := fspath.Rel(base(), path); ok {
			if a, ok := ages[filepath.ToSlash(rel)]; ok {
				age = a
			}
		}
		x.Upsert(path, index.Entry{MTime: now.Add(-age).UnixNano(), IsDir: isDir})
	}
	for _, p := range paths {
		add(filepath.Join(base(), filepath.FromSlash(p)), strings.HasSuffix(p, "/"))
	}
	return x
}

func run(t testing.TB, x *index.Index, query string, opt Options) Result {
	t.Helper()
	q, err := Parse(query)
	if err != nil {
		t.Fatal(err)
	}
	opt.Now = now
	res, err := Run(context.Background(), x, q, opt)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func names(r Result) []string {
	out := []string{}
	for _, h := range r.Hits {
		rel, _ := fspath.Rel(base(), h.Path)
		out = append(out, filepath.ToSlash(rel))
	}
	return out
}

func TestMatching(t *testing.T) {
	x := build(t, []string{
		"Projects/Apollo/Design Notes.docx",
		"Projects/Apollo/src/main.go",
		"Projects/Apollo/src/domain/user.go",
		"Projects/Zeus/src/main.go",
		"Documents/Annual Report 2024.PDF",
		"Documents/年度报告.docx",
		"Documents/ÜBERSICHT.txt",
	}, nil)
	for _, c := range []struct {
		query string
		want  []string // in any order
	}{
		{"REPORT", []string{"Documents/Annual Report 2024.PDF"}},
		{"port 2024 ann", []string{"Documents/Annual Report 2024.PDF"}},
		{"zeus main", []string{"Projects/Zeus/src/main.go"}},         // path and name
		{"kim annual", []string{"Documents/Annual Report 2024.PDF"}}, // part of the root's path
		{"users-nope main", []string{}},
		{"报告", []string{"Documents/年度报告.docx"}},
		{"übersicht", []string{"Documents/ÜBERSICHT.txt"}},
		{`"report 2024"`, []string{"Documents/Annual Report 2024.PDF"}},
		{`"2024 report"`, []string{}},
		{"*.pdf", []string{"Documents/Annual Report 2024.PDF"}},
		{"ann*2024", []string{"Documents/Annual Report 2024.PDF"}},
		// Words with a separator.
		{"zeus/src/main", []string{"Projects/Zeus/src/main.go"}},
		{"src/main", []string{"Projects/Apollo/src/main.go", "Projects/Zeus/src/main.go"}},
		{"rc/ma", []string{"Projects/Apollo/src/main.go", "Projects/Zeus/src/main.go"}},
		{"src/ain", []string{}},     // the name has to start with it
		{"apollo/main", []string{}}, // not adjacent
		{"/main", []string{"Projects/Apollo/src/main.go", "Projects/Zeus/src/main.go"}}, // "domain" does not start with it
		{"domain/", []string{"Projects/Apollo/src/domain/user.go"}},
		{"kim/doc report", []string{"Documents/Annual Report 2024.PDF"}}, // starts inside the root's path
		{base() + "/Projects/Zeus/src/main.go", []string{"Projects/Zeus/src/main.go"}},
	} {
		got := names(run(t, x, c.query, Options{Kind: Files, NoFuzzy: true}))
		slices.Sort(got)
		slices.Sort(c.want)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q:\n got %q\nwant %q", c.query, got, c.want)
		}
	}
	if got := names(run(t, x, "apollo", Options{Kind: Dirs})); !reflect.DeepEqual(got, []string{"Projects/Apollo", "Projects/Apollo/src", "Projects/Apollo/src/domain"}) {
		t.Errorf("directories only: %q", got)
	}
	// The root itself can be found by its name and by its full path.
	for _, q := range []string{"kim", base()} {
		if got := run(t, x, q, Options{Kind: Dirs}); len(got.Hits) == 0 || got.Hits[0].Path != base() {
			t.Errorf("%q does not find the root first: %q", q, names(got))
		}
	}
}

func TestRanking(t *testing.T) {
	day := 24 * time.Hour
	x := build(t, []string{
		"a/report",             // exact
		"a/report.docx",        // name without extension
		"a/report-2019.docx",   // prefix
		"b/annual-report.docx", // start of a word
		"b/misreported.docx",   // inside a word
		"reports/budget.xlsx",  // path only
		"b/zreport new.txt",
		"b/yreport old.txt",
	}, map[string]time.Duration{
		// The weaker the match, the newer the file: recency must not win.
		"b/misreported.docx": 1 * day, "reports/budget.xlsx": 0, "b/annual-report.docx": 30 * day,
		"b/zreport new.txt": 2 * day, "b/yreport old.txt": 900 * day,
	})
	want := []string{
		"a/report", "a/report.docx", "a/report-2019.docx", "b/annual-report.docx",
		"b/misreported.docx", "b/zreport new.txt", "b/yreport old.txt", // same quality: newest first
		"reports/budget.xlsx",
	}
	res := run(t, x, "report", Options{Kind: Files})
	if got := names(res); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if res.Total != len(want) || res.Fuzzy {
		t.Errorf("total %d, fuzzy %v", res.Total, res.Fuzzy)
	}
	if got := names(run(t, x, "report", Options{Kind: Files, Limit: 3})); !reflect.DeepEqual(got, want[:3]) {
		t.Errorf("limit 3: %q", got)
	}

	// Several words that make up the name beat the same words elsewhere.
	x = build(t, []string{"annual report.pdf", "annual figures for the report.pdf", "report/annual"}, nil)
	if got := names(run(t, x, "annual report", Options{Kind: Files})); got[0] != "annual report.pdf" {
		t.Errorf("%q", got)
	}
	// An empty query lists what changed last.
	x = build(t, []string{"old", "new", "newer"}, map[string]time.Duration{"new": 2 * day, "newer": day})
	if got := names(run(t, x, " ", Options{Kind: Files})); !reflect.DeepEqual(got, []string{"newer", "new", "old"}) {
		t.Errorf("%q", got)
	}
}

func TestFuzzyFallback(t *testing.T) {
	x := build(t, []string{"Quarterly Business Review 2024.pptx", "qbr_24.xlsx", "unrelated.txt", "报告汇总.docx", "报汇告.txt"}, nil)
	res := run(t, x, "qbr24", Options{})
	if got := names(res); !res.Fuzzy || !reflect.DeepEqual(got, []string{"qbr_24.xlsx", "Quarterly Business Review 2024.pptx"}) {
		t.Errorf("fuzzy %v: %q", res.Fuzzy, got)
	}
	// Characters are matched as a whole, not byte by byte.
	if got := names(run(t, x, "报告总", Options{})); !reflect.DeepEqual(got, []string{"报告汇总.docx"}) {
		t.Errorf("%q", got)
	}
	for _, q := range []string{"zzz", "qz"} {
		if res := run(t, x, q, Options{}); res.Total != 0 || res.Fuzzy {
			t.Errorf("%q: %+v", q, res)
		}
	}
	if res := run(t, x, "qbr24", Options{NoFuzzy: true}); res.Total != 0 {
		t.Errorf("NoFuzzy: %q", names(res))
	}
	if res := run(t, x, "qbr_2", Options{}); res.Fuzzy || res.Total != 1 {
		t.Errorf("exact match marked as fuzzy: %+v", res)
	}
}

func TestParse(t *testing.T) {
	if _, err := Parse(strings.Repeat("a b c d ", 100)); err != nil {
		t.Errorf("repeated words: %v", err)
	}
	var many []string
	for i := range 33 {
		many = append(many, fmt.Sprint("w", i))
	}
	if _, err := Parse(strings.Join(many, " ")); err != ErrTooLong {
		t.Errorf("33 words: %v", err)
	}
	deep := strings.Repeat("x/", 40) + "f"
	x := build(t, []string{deep}, nil)
	if got := names(run(t, x, deep, Options{})); !slices.Contains(got, deep) {
		t.Error("path with 40 components not found")
	}
}

// TestAgainstReference compares the search with a direct implementation of its
// definition - every word occurs in the path - on random trees and queries. The
// reference ranks with the same functions, so this covers the directory pass,
// the signature filter, the heap and the parallel merge.
func TestAgainstReference(t *testing.T) {
	defer func(n int) { chunk = n }(chunk)
	chunk = 50 // many boundaries, and work for several goroutines
	r := rand.New(rand.NewSource(7))
	syll := []string{"re", "port", "ma", "in", "src", "te", "st", "doc", "-", "_", ".", " ", "Ab", "ß", "报", "1", "20"}
	name := func() string {
		var b strings.Builder
		for range 1 + r.Intn(4) {
			b.WriteString(syll[r.Intn(len(syll))])
		}
		return cmp.Or(strings.Trim(b.String(), ". "), "n")
	}
	found := 0
	for round := range 30 {
		x := index.New([]string{base()})
		x.AddRoots()
		dirs := []string{base()}
		for range 100 + r.Intn(2000) {
			path := fspath.Join(dirs[r.Intn(len(dirs))], name())
			if x.HasDir(path) {
				continue
			}
			isDir := r.Intn(5) == 0
			x.Upsert(path, index.Entry{MTime: now.UnixNano() - r.Int63n(int64(3000*time.Hour)), IsDir: isDir})
			if isDir {
				dirs = append(dirs, path)
			}
			if r.Intn(30) == 0 { // leave gaps
				x.Remove(dirs[r.Intn(len(dirs))])
				dirs = slices.DeleteFunc(dirs, func(d string) bool { return !x.HasDir(d) })
			}
		}
		var all []string
		x.View(func(v index.View) {
			for id := index.ID(1); id < index.ID(v.Len()); id++ {
				if v.Live(id) || r.Intn(20) == 0 {
					all = append(all, string(v.AppendPath(nil, id)))
				}
			}
		})
		for range 60 {
			// Words are pieces of an existing path, mostly of the same one.
			path := []rune(all[r.Intn(len(all))])
			var words []string
			for range 1 + r.Intn(3) {
				if r.Intn(10) == 0 {
					path = []rune(all[r.Intn(len(all))])
				}
				// Rather the end of the path than the root all have in common.
				from := len(path) - 1 - min(r.Intn(len(path)), r.Intn(len(path)))
				words = append(words, string(path[from:min(len(path), from+1+r.Intn(5+r.Intn(15)))]))
			}
			query, opt := strings.Join(words, " "), Options{NoFuzzy: true, Limit: 1 + r.Intn(50), Kind: Kind(max(0, r.Intn(6)-3))}
			q, err := Parse(query)
			if err != nil {
				t.Fatal(err)
			}
			got := run(t, x, query, opt)
			wantScores, total := reference(x, query, q, opt)
			var scores []int
			for _, h := range got.Hits {
				scores = append(scores, h.Score)
			}
			if got.Total != total || !slices.Equal(scores, wantScores) {
				t.Fatalf("round %d, %q (%d entries, %+v):\n got %d %v\nwant %d %v", round, query, x.Stats().Files, opt, got.Total, scores, total, wantScores)
			}
			if total > 0 {
				found++
			}
		}
	}
	if found < 1200 {
		t.Errorf("only %d of 1800 queries matched anything, the test has become meaningless", found)
	}
}

// reference returns the scores of the best matches and the number of matches.
func reference(x *index.Index, query string, q Query, opt Options) (scores []int, total int) {
	words := strings.Fields(strings.ToLower(filepath.FromSlash(query)))
	slices.Sort(words)
	words = slices.Compact(words)
	x.View(func(v index.View) {
		for id := index.ID(1); id < index.ID(v.Len()); id++ {
			if !v.Live(id) || opt.Kind == Files && v.IsDir(id) || opt.Kind == Dirs && !v.IsDir(id) {
				continue
			}
			path := strings.ToLower(string(v.AppendPath(nil, id)))
			dir, name := fspath.Split(path)
			sum, typed, ok := 0, 0, true
			for _, w := range words {
				best := 0
				if i := strings.LastIndexByte(w, fspath.Sep); i < 0 {
					best = quality([]byte(name), []byte(w))
				} else if tail := w[i+1:]; strings.HasSuffix(dir, w[:i]) && strings.HasPrefix(name, tail) {
					if best = qualityPath; tail != "" {
						best = prefixQuality([]byte(name), []byte(tail))
					}
				}
				if best > qualityPath {
					typed += len(w) - strings.LastIndexByte(w, fspath.Sep) - 1
				}
				if best == 0 && strings.Contains(path, w) {
					best = qualityPath
				}
				if best == 0 {
					ok = false
				}
				sum += best
			}
			if !ok {
				continue
			}
			if q.whole != nil && strings.HasPrefix(name, string(q.whole)) {
				sum = len(words) * prefixQuality([]byte(name), q.whole)
			}
			s := &searcher{now: now.UnixNano()}
			total++
			scores = append(scores, sum*100+int(s.recency(v.MTime(id)))+399*min(typed, len(name))/len(name))
		}
	})
	slices.Sort(scores)
	slices.Reverse(scores)
	return scores[:min(len(scores), opt.Limit)], total
}

func TestCancelled(t *testing.T) {
	x := build(t, []string{"a"}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	q, _ := Parse("a")
	if _, err := Run(ctx, x, q, Options{}); err != context.Canceled {
		t.Errorf("err = %v", err)
	}
}

// synthetic builds an index that resembles a developer's laptop: directories of
// about ten files, eight levels deep, names of 20 to 30 characters.
func synthetic(n int) *index.Index {
	r := rand.New(rand.NewSource(1))
	words := strings.Fields("report annual budget project invoice draft final notes meeting design service client handler test config module index search window laptop Quarterly Review Customer Data Import Export Backup Archive Image Photo")
	exts := strings.Fields(".docx .xlsx .pdf .go .cs .json .md .png .txt .dll .xml .pptx")
	word := func() string { return words[r.Intn(len(words))] }
	x := index.New([]string{base()})
	x.AddRoots()
	queue := []string{base()}
	for count := 0; count < n; {
		i := r.Intn(min(len(queue), 200))
		d := queue[i]
		queue[i] = queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		es := make([]index.Entry, 0, 16)
		for range 5 + r.Intn(12) {
			es = append(es, index.Entry{
				Name: fmt.Sprintf("%s_%s-%d%s", word(), word(), count, exts[r.Intn(len(exts))]),
				Size: r.Int63n(1 << 20), MTime: now.UnixNano() - r.Int63n(int64(5*365*24*time.Hour)),
			})
			count++
		}
		for range 2 {
			es = append(es, index.Entry{Name: fmt.Sprintf("%s %d", word(), count), MTime: now.UnixNano(), IsDir: true})
			count++
		}
		x.SyncDir(d, 0, es)
		for _, e := range es {
			if e.IsDir {
				queue = append(queue, fspath.Join(d, e.Name))
			}
		}
	}
	return x
}

func BenchmarkSearch(b *testing.B) {
	for _, n := range []int{300_000, 1_000_000} {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		x := synthetic(n)
		runtime.GC()
		runtime.ReadMemStats(&after)
		b.Logf("%d entries: %+v, heap %d MB", n, x.Stats(), (after.HeapAlloc-before.HeapAlloc)>>20)
		for _, bm := range []struct{ name, query string }{
			{"selective", "-12345"},
			{"three words", "report 77 .pdf"},
			{"with separator", "budget 1/quarterly"},
			{"one letter", "a"},
			{"empty", ""},
			{"fuzzy", "qtrlyrvw99"}, // no substring match: two passes
		} {
			b.Run(fmt.Sprintf("%dk/%s", n/1000, bm.name), func(b *testing.B) {
				q, _ := Parse(bm.query)
				b.ReportAllocs()
				total := 0
				for b.Loop() {
					res, _ := Run(context.Background(), x, q, Options{Limit: 100, Now: now})
					total = res.Total
				}
				b.ReportMetric(float64(total), "matches")
			})
		}
	}
}
