// Package scanner reads directories: what is in them, what to leave out, and
// how to get through a whole tree quickly.
package scanner

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"

	"github.com/GuHuiX0/everything/internal/fspath"
	"github.com/GuHuiX0/everything/internal/index"
)

// Listing is the contents of a directory.
type Listing struct {
	MTime   int64         // of the directory itself
	Entries []index.Entry // everything that belongs in the index
	Subdirs []string      // names of the subdirectories to descend into
}

// List reads one directory.
//
// Ignored names are left out, and so is everything that merely points somewhere
// else: symbolic links, junctions and volume mount points. Links are never
// followed, which also makes cycles impossible.
//
// The listing is complete or there is an error, never both.
func List(dir string, ig *Ignore) (Listing, error) {
	f, err := openDir(dir)
	if err != nil {
		return Listing{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return Listing{}, err
	}
	l := Listing{MTime: fi.ModTime().UnixNano()}
	for {
		// On Windows a listing includes size, times and attributes, so Info
		// costs nothing extra. Elsewhere it is one lstat per entry.
		batch, err := f.ReadDir(512)
		for _, d := range batch {
			fi, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue // deleted since it was listed
			}
			if err != nil {
				return Listing{}, err
			}
			keep, descend := classify(fi)
			if !keep || ig.Match(dir, fi.Name(), fi.IsDir()) {
				continue
			}
			l.Entries = append(l.Entries, toEntry(fi))
			if descend {
				l.Subdirs = append(l.Subdirs, fi.Name())
			}
		}
		if err == io.EOF {
			return l, nil
		}
		if err != nil {
			return Listing{}, err
		}
	}
}

// Stat reads a single file or directory. ok is false if it exists but does not
// belong in the index. descend is false for directories that must not be read.
func Stat(path string, ig *Ignore) (e index.Entry, ok, descend bool, err error) {
	fi, err := os.Lstat(fspath.Raw(path))
	if err != nil {
		return e, false, false, err
	}
	keep, descend := classify(fi)
	dir, name := fspath.Split(path)
	if !keep || ig.Match(dir, name, fi.IsDir()) {
		return e, false, false, nil
	}
	e = toEntry(fi)
	e.Name = name
	return e, true, descend, nil
}

// Identify opens a directory, following links, and returns information about it
// that os.SameFile can compare later, even after the path has come to mean a
// different directory. That it can be opened also shows that it is accessible.
func Identify(dir string) (fs.FileInfo, error) {
	f, err := openDir(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err == nil && !fi.IsDir() {
		err = &fs.PathError{Op: "open", Path: dir, Err: syscall.ENOTDIR}
	}
	return fi, err
}

func toEntry(fi fs.FileInfo) index.Entry {
	e := index.Entry{Name: fi.Name(), MTime: fi.ModTime().UnixNano(), IsDir: fi.IsDir()}
	if !e.IsDir {
		e.Size = fi.Size() // meaningless and platform dependent for directories
	}
	return e
}
