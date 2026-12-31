package watcher

import (
	"strings"
	"sync"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/windows"
)

// fsnotifyFixes works around problems of fsnotify 1.9.0 on Windows:
//
//   - Remove must not be called. If a notification for the directory is waiting
//     to be processed at that moment, the directory handle is closed twice. By
//     the second time its number may belong to another file of this process, for
//     example the database.
//   - Adding a directory that is being watched already loses notifications.
//   - A directory that is moved into another one is reported under its old path
//     forever, even if it is added again.
//   - When "foo" is renamed to "new", "foobar" is reported as "new\bar" from
//     then on. "New folder" and "New folder (2)" are enough for that.
//
// So a directory is added only once, which takes its file ID to find out, and
// never removed. Watches of deleted directories end by themselves. When paths
// have become wrong the whole Watcher is replaced.
type fsnotifyFixes struct {
	mu  sync.Mutex
	ids map[fileID]string // path under which each directory was added
}

type fileID struct{ volume, high, low uint32 }

func (r *fsnotifyRoot) add(dir string) error {
	id, err := identify(dir)
	if err != nil {
		return err
	}
	r.mu.Lock()
	path, known := r.ids[id]
	if !known {
		if r.ids == nil {
			r.ids = map[fileID]string{}
		}
		r.ids[id] = dir
	}
	r.mu.Unlock()
	if known && path != dir {
		return errMoved
	}
	if known {
		return nil
	}
	// The default buffer is 64 KB, twice, for every directory.
	err = r.w.AddWith(dir, fsnotify.WithBufferSize(8192))
	if err != nil {
		r.mu.Lock()
		delete(r.ids, id)
		r.mu.Unlock()
	}
	return err
}

func (r *fsnotifyRoot) remove(string) {}

func harmless(error) bool { return false }

// confused reports whether renaming path makes fsnotify change the paths of
// other watches.
func (s *fsnotifySource) confused(r *fsnotifyRoot, path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for dir := range r.dirs {
		if strings.HasPrefix(dir, path) {
			return true
		}
	}
	return false
}

func identify(dir string) (id fileID, err error) {
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return id, err
	}
	h, err := windows.CreateFile(path, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return id, err
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(h, &fi)
	return fileID{fi.VolumeSerialNumber, fi.FileIndexHigh, fi.FileIndexLow}, err
}
