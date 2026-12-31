// Package store keeps a snapshot of the index in an SQLite database, so that a
// new process can search at once instead of scanning the disk first.
//
// The database is only read at startup and only written in batches. Searches
// never touch it. It can be rebuilt from the disk at any time, so a damaged file
// is put aside and replaced rather than repaired.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/GuHuiX0/everything/internal/index"
)

// schemaVersion is stored in the database. Files with another version are
// replaced.
const schemaVersion = 1

// The id is that of the in-memory index. This makes the table its own and only
// index: changes are written by id, so there is no need for a second B-tree over
// the paths, which would double the size of the file and the time to write it.
const schema = `
CREATE TABLE files (
	id         INTEGER PRIMARY KEY,
	path       TEXT    NOT NULL,
	name_lower TEXT    NOT NULL,
	size       INTEGER NOT NULL,
	mtime_ns   INTEGER NOT NULL,
	is_dir     INTEGER NOT NULL
) STRICT;
CREATE TABLE meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
) STRICT, WITHOUT ROWID;
`

const (
	readers = 4 // connections used to load

	// maxID guards against allocating memory for a nonsensical id.
	maxID = 1 << 27
)

// Variables so that tests can make them small.
var (
	loadBatch int64 = 1 << 14 // ids per query when loading
	saveBatch       = 50_000  // rows per transaction when saving, which bounds the size of the WAL
)

// ErrDamaged is returned by Load if the snapshot is unusable. Call Recreate.
var ErrDamaged = errors.New("snapshot is damaged")

// Store is an open snapshot.
type Store struct {
	path string
	db   *sql.DB // nil after a Recreate that failed
}

// Open opens the snapshot at path and creates it if necessary. A file that is
// damaged or has another version is replaced by an empty one.
func Open(path string) (*Store, error) {
	if strings.Contains(path, "?") {
		return nil, fmt.Errorf("%s: path must not contain a question mark", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	s := &Store{path: path}
	err := s.open()
	if errors.Is(err, ErrDamaged) {
		err = s.Recreate()
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func (s *Store) open() error {
	db, err := sql.Open("sqlite", s.path+
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(readers + 1)
	// Prepared statements and page caches are of no use between saves.
	db.SetConnMaxIdleTime(10 * time.Second)

	var version int
	if err = db.QueryRow(`PRAGMA user_version`).Scan(&version); err == nil && version == 0 {
		_, err = db.Exec(fmt.Sprintf("BEGIN IMMEDIATE; %s PRAGMA user_version = %d; COMMIT", schema, schemaVersion))
		version = schemaVersion
	}
	if err == nil && version != schemaVersion {
		err = fmt.Errorf("%w: version %d instead of %d", ErrDamaged, version, schemaVersion)
	}
	if err != nil {
		db.Close()
		return check(err)
	}
	s.db = db
	return nil
}

// check turns the SQLite errors for broken files into ErrDamaged. Others, such
// as a full disk or missing permissions, do not mean that there is anything
// wrong with the snapshot.
func check(err error) error {
	if e := (*sqlite.Error)(nil); errors.As(err, &e) {
		switch e.Code() & 0xff { // the primary result code
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB, sqlite3.SQLITE_ERROR:
			return fmt.Errorf("%w: %w", ErrDamaged, err)
		}
	}
	return err
}

// Recreate replaces the snapshot with an empty one. The old file is kept as
// index.db.damaged until the next time. If that fails, for example because
// another program is reading the file, the next Save tries it again.
func (s *Store) Recreate() error {
	if s.db != nil {
		s.db.Close()
		s.db = nil
	}
	if err := os.Rename(s.path, s.path+".damaged"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(s.path + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return s.open()
}

// Close closes the database. SQLite then folds the write-ahead log into it.
func (s *Store) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Load reads the snapshot into x, which must be empty, and returns the number
// of rows. x can be searched meanwhile.
func (s *Store) Load(ctx context.Context, x *index.Index) (int, error) {
	// Loading uses several connections, which do not see the same state if
	// another process saves in between. data_version tells whether one did.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, check(err)
	}
	defer conn.Close()
	for {
		var before, after int
		if err := conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&before); err != nil {
			return 0, check(err)
		}
		n, err := s.load(ctx, conn, x)
		if err != nil {
			return n, check(err)
		}
		if err := conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&after); err != nil {
			return 0, check(err)
		}
		if before == after {
			return n, nil
		}
		x.Reset()
	}
}

func (s *Store) load(ctx context.Context, conn *sql.Conn, x *index.Index) (n int, err error) {
	// When this returns, whether it has worked or not, nothing may use the
	// database any more: it might be closed next, and its file renamed.
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var last int64
	if err := conn.QueryRowContext(ctx, `SELECT coalesce(max(id), 0) FROM files`).Scan(&last); err != nil {
		return 0, err
	}
	if last > maxID {
		return 0, fmt.Errorf("%w: id %d", ErrDamaged, last)
	}

	// Ranges of ids are read in parallel but added in order. The channel of
	// channels is the queue of ranges; its size limits how many are in flight.
	type part struct {
		rows []index.Row
		err  error
	}
	parts := make(chan chan part, min(readers, runtime.GOMAXPROCS(0))-1)
	wg.Go(func() {
		defer close(parts)
		for lo := int64(1); lo <= last; lo += loadBatch {
			ch := make(chan part, 1)
			wg.Go(func() {
				rows, err := s.read(ctx, lo, lo+loadBatch)
				ch <- part{rows, err}
			})
			select {
			case parts <- ch:
			case <-ctx.Done():
				return
			}
		}
	})
	l := x.NewLoader(int(last))
	for ch := range parts {
		p := <-ch
		if p.err != nil {
			return n, p.err
		}
		l.Add(p.rows)
		n += len(p.rows)
	}
	return n, ctx.Err()
}

func (s *Store) read(ctx context.Context, lo, hi int64) ([]index.Row, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, path, size, mtime_ns, is_dir FROM files WHERE id >= ? AND id < ? ORDER BY id`, lo, hi)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]index.Row, 0, hi-lo)
	for rows.Next() {
		var r index.Row
		if err := rows.Scan(&r.ID, &r.Path, &r.Size, &r.MTime, &r.IsDir); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Save writes what has changed in x since the last Save and returns the number
// of rows written or deleted. If it fails, the next Save tries them again.
//
// It must not run at the same time as another Save or x.Compact.
func (s *Store) Save(ctx context.Context, x *index.Index) (int, error) {
	if s.db == nil {
		if err := s.Recreate(); err != nil {
			return 0, err
		}
	}
	ids, renumbered := x.TakeChanges()
	if len(ids) == 0 && !renumbered {
		return 0, nil
	}
	if err := s.save(ctx, x, ids, renumbered); err != nil {
		x.RestoreChanges(ids, renumbered)
		return 0, check(err)
	}
	return len(ids), nil
}

func (s *Store) save(ctx context.Context, x *index.Index, ids []index.ID, renumbered bool) error {
	if renumbered {
		// The old and the new ids do not mix: all or nothing.
		return s.write(ctx, x, ids, true)
	}
	// Directories come before what is in them, so the snapshot is usable even
	// if the process dies between two transactions.
	for batch := range slices.Chunk(ids, saveBatch) {
		if err := s.write(ctx, x, batch, false); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) write(ctx context.Context, x *index.Index, ids []index.ID, replace bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // does nothing after Commit
	if replace {
		if _, err := tx.ExecContext(ctx, `DELETE FROM files`); err != nil {
			return err
		}
	}
	put, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO files (id, path, name_lower, size, mtime_ns, is_dir) VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	del, err := tx.PrepareContext(ctx, `DELETE FROM files WHERE id = ?`)
	if err != nil {
		return err
	}
	var rows []index.Row
	var gone []index.ID
	for part := range slices.Chunk(ids, 4096) { // short enough not to hold up writers to the index
		rows, gone = x.Read(part, rows[:0], gone[:0])
		for i := range rows {
			r := &rows[i]
			if _, err := put.ExecContext(ctx, r.ID, r.Path, r.NameLower, r.Size, r.MTime, r.IsDir); err != nil {
				return err
			}
		}
		if replace {
			continue // the table was empty
		}
		for _, id := range gone {
			if _, err := del.ExecContext(ctx, id); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// LastScan returns the time up to which the snapshot is known to be complete. It
// is zero if there was no complete scan yet, or only one with other settings.
func (s *Store) LastScan(settings string) (time.Time, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = 'last_scan'
		AND EXISTS (SELECT 1 FROM meta WHERE key = 'settings' AND value = ?)`, settings).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, check(err)
	}
	return time.Parse(time.RFC3339, v)
}

// SetLastScan records that the snapshot is complete as of t. settings stands for
// everything that has an influence on what is in it.
func (s *Store) SetLastScan(t time.Time, settings string) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO meta (key, value) VALUES ('last_scan', ?), ('settings', ?)`,
		t.UTC().Format(time.RFC3339), settings)
	return check(err)
}
