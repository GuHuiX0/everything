package store

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GuHuiX0/everything/internal/fspath"
	"github.com/GuHuiX0/everything/internal/index"
)

var ctx = context.Background()

func TestMain(m *testing.M) {
	flag.Parse()
	if flag.Lookup("test.bench").Value.String() == "" {
		// Several ranges and transactions without having to create many rows.
		loadBatch, saveBatch = 300, 700
	}
	os.Exit(m.Run())
}

func base() string {
	if fspath.Sep == '\\' {
		return `C:\root`
	}
	return "/root"
}

func newIndex() *index.Index { return index.New([]string{base()}) }

func dump(x *index.Index) map[string]index.Entry {
	out := map[string]index.Entry{}
	x.View(func(v index.View) {
		for id := index.ID(1); id < index.ID(v.Len()); id++ {
			if v.Live(id) {
				out[string(v.AppendPath(nil, id))] = index.Entry{Name: string(v.Name(id)), Size: v.Size(id), MTime: v.MTime(id), IsDir: v.IsDir(id)}
			}
		}
	})
	return out
}

// fill adds dirs directories of files files each.
func fill(x *index.Index, dirs, files int) {
	x.AddRoots()
	var ds []index.Entry
	for d := range dirs {
		ds = append(ds, index.Entry{Name: fmt.Sprintf("Directory %d", d), IsDir: true, MTime: int64(d)})
	}
	x.SyncDir(base(), 0, ds)
	for _, d := range ds {
		var fs []index.Entry
		for f := range files {
			fs = append(fs, index.Entry{Name: fmt.Sprintf("Some Report %d - final.docx", f), Size: int64(f), MTime: 1_700_000_000_000_000_000 + int64(f)})
		}
		x.SyncDir(fspath.Join(base(), d.Name), d.MTime, fs)
	}
}

func open(t testing.TB, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func save(t testing.TB, s *Store, x *index.Index) int {
	t.Helper()
	n, err := s.Save(ctx, x)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// checkSnapshot loads the file at path into a new index and compares.
func checkSnapshot(t *testing.T, path string, want *index.Index) {
	t.Helper()
	s := open(t, path)
	defer s.Close()
	x := newIndex()
	if _, err := s.Load(ctx, x); err != nil {
		t.Fatal(err)
	}
	if got, want := dump(x), dump(want); !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot has %d entries, want %d", len(got), len(want))
	}
	if n := x.Stats().Unsaved; n != 0 {
		t.Errorf("%d unsaved changes right after loading", n)
	}
}

func TestRoundTrip(t *testing.T) {
	// A path with characters that mean something in a URI.
	path := filepath.Join(t.TempDir(), "new dir #1 100%", "index.db")
	s := open(t, path)
	x := newIndex()
	if n, err := s.Load(ctx, x); n != 0 || err != nil {
		t.Fatalf("empty snapshot: %d, %v", n, err)
	}
	fill(x, 50, 40)
	x.SyncDir(base()+string(fspath.Sep)+"Directory 7", 0, []index.Entry{{Name: "bad\xff名.txt", Size: 1 << 40, MTime: -5}})
	save(t, s, x)
	checkSnapshot(t, path, x)

	// Only changes are written after that.
	if n := save(t, s, x); n != 0 {
		t.Errorf("%d rows written without a change", n)
	}
	x.Upsert(fspath.Join(base(), "Directory 7"), index.Entry{IsDir: true, MTime: 99})
	x.Remove(fspath.Join(base(), "Directory 8"))
	x.Upsert(fspath.Join(base(), "x"), index.Entry{Size: 3})
	if n := save(t, s, x); n != 1+41+1 {
		t.Errorf("%d rows written", n)
	}
	checkSnapshot(t, path, x)

	x.Compact() // new ids
	save(t, s, x)
	checkSnapshot(t, path, x)

	when := time.Now().Truncate(time.Second)
	if err := s.SetLastScan(when, "a"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LastScan("b"); err != nil || !got.IsZero() {
		t.Errorf("LastScan with other settings = %v, %v", got, err)
	}
	if got, err := s.LastScan("a"); err != nil || !got.Equal(when) {
		t.Errorf("LastScan = %v, %v", got, err)
	}
}

func TestSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	s := open(t, path)
	x := newIndex()
	fill(x, 1, 1)
	save(t, s, x)
	s.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var row struct {
		id, size, mtime, dir int64
		path, lower          string
	}
	err = db.QueryRow(`SELECT id, path, name_lower, size, mtime_ns, is_dir FROM files WHERE name_lower LIKE '%report%'`).
		Scan(&row.id, &row.path, &row.lower, &row.size, &row.mtime, &row.dir)
	if err != nil || row.lower != "some report 0 - final.docx" || row.dir != 0 || !strings.HasSuffix(row.path, "Some Report 0 - final.docx") {
		t.Errorf("%+v, %v", row, err)
	}
}

func TestDamagedFiles(t *testing.T) {
	good := filepath.Join(t.TempDir(), "good.db")
	s := open(t, good)
	x := newIndex()
	fill(x, 100, 100)
	save(t, s, x)
	s.Close()
	content, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}

	garbage := []byte(strings.Repeat("this is not a database ", 1000))
	holes := append([]byte(nil), content...)
	for i := 20_000; i < len(holes); i++ {
		if i%8192 < 4096 {
			holes[i] = 0xA5
		}
	}
	for name, b := range map[string][]byte{
		"garbage": garbage, "truncated": content[:len(content)/2], "overwritten": holes,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index.db")
			os.WriteFile(path, b, 0o600)
			// Either Open notices and starts over, or Load reports it. What must
			// not happen is that part of the files goes missing silently.
			s := open(t, path)
			x := newIndex()
			n, err := s.Load(ctx, x)
			if errors.Is(err, ErrDamaged) {
				if err := s.Recreate(); err != nil {
					t.Fatal(err)
				}
				x.Reset()
				n, err = s.Load(ctx, x)
			}
			if n != 0 || err != nil {
				t.Fatalf("loaded %d rows of a damaged snapshot, %v", n, err)
			}
			fill(x, 2, 2)
			save(t, s, x)
			checkSnapshot(t, path, x)
			if _, err := os.Stat(path + ".damaged"); err != nil {
				t.Error("the damaged file was not kept:", err)
			}
		})
	}

	t.Run("other version", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "index.db")
		db, _ := sql.Open("sqlite", path)
		if _, err := db.Exec(`CREATE TABLE files (something); PRAGMA user_version = 99`); err != nil {
			t.Fatal(err)
		}
		db.Close()
		s := open(t, path)
		if n, err := s.Load(ctx, newIndex()); n != 0 || err != nil {
			t.Errorf("Load = %d, %v", n, err)
		}
	})
}

// TestLoadStops checks that nothing uses the database any more after Load has
// failed. Recreate, which comes next, closes it and renames the file.
func TestLoadStops(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "index.db"))
	x := newIndex()
	fill(x, 30, 100)
	save(t, s, x)
	// The first part fails at once, while the others are still being read.
	if _, err := s.db.Exec(`UPDATE files SET is_dir = 2 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		if _, err := s.Load(ctx, newIndex()); err == nil {
			t.Fatal("wrong row accepted")
		}
		if n := s.db.Stats().InUse; n != 0 {
			t.Fatalf("%d connections are still in use", n)
		}
	}
}

// TestRecreateFails checks that saving works again as soon as the damaged file
// can be moved out of the way.
func TestRecreateFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	s := open(t, path)
	x := newIndex()
	fill(x, 3, 3)
	save(t, s, x)

	obstacle := path + ".damaged"
	if err := os.Mkdir(obstacle, 0o700); err != nil {
		t.Fatal(err)
	}
	x.Compact() // makes Save write everything
	if err := s.Recreate(); err == nil {
		t.Fatal("Recreate has replaced a directory")
	}
	if n, err := s.Save(ctx, x); err == nil || n != 0 {
		t.Fatalf("Save = %d, %v", n, err)
	}
	if err := os.Remove(obstacle); err != nil {
		t.Fatal(err)
	}
	if n := save(t, s, x); n != 1+3+9 {
		t.Errorf("%d rows written afterwards", n)
	}
	checkSnapshot(t, path, x)
}

func TestFailedSaveIsRepeated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	s := open(t, path)
	x := newIndex()
	fill(x, 3, 3)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Save(cancelled, x); err == nil || errors.Is(err, ErrDamaged) {
		t.Fatalf("Save with a cancelled context: %v", err)
	}
	if n := save(t, s, x); n != 1+3+9 {
		t.Errorf("%d rows written the second time", n)
	}
	checkSnapshot(t, path, x)
}

// TestLoadWhileSaving loads repeatedly while another connection pool, standing
// in for another process, replaces the snapshot under new ids. Every load has to
// see one of the complete states.
func TestLoadWhileSaving(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	writer := open(t, path)
	x := newIndex()
	fill(x, 40, 100)
	save(t, writer, x)
	want := x.Stats().Files

	stop, stopped := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				stopped <- nil
				return
			default:
			}
			// Replace one directory, so that ids shift, and save everything.
			x.Remove(fspath.Join(base(), "Directory 0"))
			fill(x, 40, 100)
			x.Compact()
			if _, err := writer.Save(ctx, x); err != nil {
				stopped <- err
				return
			}
			time.Sleep(100 * time.Millisecond) // give the reader a chance to get through
		}
	}()
	reader := open(t, path)
	for range 8 {
		y := newIndex()
		if _, err := reader.Load(ctx, y); err != nil {
			t.Error(err)
		}
		if got := y.Stats().Files; got != want {
			t.Errorf("loaded %d files, want %d", got, want)
		}
	}
	close(stop)
	if err := <-stopped; err != nil {
		t.Error(err)
	}
}

func BenchmarkLoadSave(b *testing.B) {
	for _, n := range []int{300, 1000} {
		path := filepath.Join(b.TempDir(), "index.db")
		s := open(b, path)
		x := newIndex()
		fill(x, n*100, 9)
		start := time.Now()
		save(b, s, x)
		b.Logf("%dk rows saved in %v", n, time.Since(start))
		b.Run(fmt.Sprintf("Load/%dk", n), func(b *testing.B) {
			for b.Loop() {
				if _, err := s.Load(ctx, newIndex()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
