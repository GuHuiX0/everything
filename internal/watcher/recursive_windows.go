package watcher

import (
	"errors"
	"os"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/GuHuiX0/everything/internal/fspath"
)

const (
	// bufferSize is how much the kernel can store between two reads: a few
	// thousand notifications. Network drives do not support more than 64 KB.
	bufferSize        = 1 << 20
	networkBufferSize = 64 << 10

	notifyFilter = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME |
		windows.FILE_NOTIFY_CHANGE_LAST_WRITE | windows.FILE_NOTIFY_CHANGE_SIZE
)

// recursiveSource watches whole trees with one directory handle for each root.
type recursiveSource struct {
	sink *Watcher

	mu     sync.Mutex
	roots  map[string]*rootWatch
	closed bool
	wg     sync.WaitGroup
}

func newRecursive(sink *Watcher) source {
	return &recursiveSource{sink: sink, roots: map[string]*rootWatch{}}
}

// rootWatch is shared with the kernel while a read is in progress, so it has to
// stay on the heap and must not be freed before the read is over.
type rootWatch struct {
	root string
	done chan struct{} // closed when the handles are
	dir  windows.Handle
	stop windows.Handle // event that ends run
	ov   windows.Overlapped
	buf  []uint32 // the kernel wants it aligned to 4 bytes
}

func (s *recursiveSource) addRoot(root string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.roots[root] != nil || s.closed {
		return nil
	}
	r, err := openRoot(root)
	if err != nil {
		return err
	}
	// Start the first read here, not in run: once addRoot returns, nothing that
	// changes may be missed.
	if err := r.read(); err != nil {
		r.closeHandles()
		return err
	}
	s.roots[root] = r
	s.wg.Go(func() {
		err := r.run(s.sink)
		s.mu.Lock()
		if s.roots[root] == r {
			delete(s.roots, root) // allows addRoot to try again
		}
		s.mu.Unlock()
		r.closeHandles()
		close(r.done)
		if err != nil {
			// Typically the directory was deleted or the drive removed.
			s.sink.opt.Log.Warn("watching for changes: "+err.Error(), "root", root)
			s.sink.lost(root)
		}
	})
	return nil
}

func (s *recursiveSource) removeRoot(root string) {
	s.mu.Lock()
	r := s.roots[root]
	if r != nil {
		windows.SetEvent(r.stop) // the handle is valid as long as r is in the map
		delete(s.roots, root)
	}
	s.mu.Unlock()
	if r != nil {
		<-r.done
	}
}

func openRoot(root string) (*rootWatch, error) {
	path, err := windows.UTF16PtrFromString(fspath.Raw(root))
	if err != nil {
		return nil, err
	}
	r := &rootWatch{root: root, done: make(chan struct{}), buf: make([]uint32, bufferSize/4)}
	r.dir, err = windows.CreateFile(path, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return nil, &os.PathError{Op: "watch", Path: root, Err: err}
	}
	if r.stop, err = windows.CreateEvent(nil, 1, 0, nil); err == nil {
		r.ov.HEvent, err = windows.CreateEvent(nil, 1, 0, nil)
	}
	if err != nil {
		r.closeHandles()
		return nil, err
	}
	return r, nil
}

func (r *rootWatch) closeHandles() {
	for _, h := range []windows.Handle{r.dir, r.stop, r.ov.HEvent} {
		if h != 0 {
			windows.CloseHandle(h)
		}
	}
}

// read asks the kernel for the next notifications. The answer arrives in buf when
// the event ov.HEvent is signalled.
func (r *rootWatch) read() error {
	err := windows.ReadDirectoryChanges(r.dir, (*byte)(unsafe.Pointer(&r.buf[0])), uint32(len(r.buf)*4),
		true, notifyFilter, nil, &r.ov, 0)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) && len(r.buf)*4 > networkBufferSize {
		r.buf = r.buf[:networkBufferSize/4]
		return r.read()
	}
	return os.NewSyscallError("ReadDirectoryChanges", err)
}

// run handles notifications until stop is signalled or the watch breaks. A read
// is in progress when it is called.
func (r *rootWatch) run(sink *Watcher) error {
	for {
		which, err := windows.WaitForMultipleObjects([]windows.Handle{r.stop, r.ov.HEvent}, false, windows.INFINITE)
		if err != nil {
			return os.NewSyscallError("WaitForMultipleObjects", err)
		}
		var n uint32
		if which == windows.WAIT_OBJECT_0 {
			windows.CancelIoEx(r.dir, &r.ov)
			windows.GetOverlappedResult(r.dir, &r.ov, &n, true) // until the kernel lets go of buf
			return nil
		}
		err = windows.GetOverlappedResult(r.dir, &r.ov, &n, false)
		switch {
		case err == nil && n > 0:
			r.parse(n, sink)
		case err == nil || errors.Is(err, windows.ERROR_NOTIFY_ENUM_DIR):
			// The kernel's buffer overflowed: more happened than could be stored.
			sink.opt.Log.Info("too many changes at once, scanning again", "root", r.root)
			sink.lost(r.root)
		default:
			return os.NewSyscallError("ReadDirectoryChanges", err)
		}
		if err := r.read(); err != nil {
			return err
		}
	}
}

// parse goes through the FILE_NOTIFY_INFORMATION records in the first n bytes of
// the buffer.
func (r *rootWatch) parse(n uint32, sink *Watcher) {
	const header = uint32(unsafe.Offsetof(windows.FileNotifyInformation{}.FileName))
	for off := uint32(0); off+header <= n; {
		rec := (*windows.FileNotifyInformation)(unsafe.Add(unsafe.Pointer(&r.buf[0]), off))
		if rec.FileNameLength > n-off-header {
			sink.lost(r.root) // cannot happen
			return
		}
		name := windows.UTF16ToString(unsafe.Slice(&rec.FileName, rec.FileNameLength/2))
		created := rec.Action == windows.FILE_ACTION_ADDED || rec.Action == windows.FILE_ACTION_RENAMED_NEW_NAME
		sink.changed(r.root, fspath.Join(r.root, name), created)
		if rec.NextEntryOffset == 0 {
			return
		}
		off += rec.NextEntryOffset
	}
}

func (s *recursiveSource) addDir(string, string) error { return nil }
func (s *recursiveSource) removeDir(string, string)    {}

func (s *recursiveSource) watched() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.roots)
}

func (s *recursiveSource) close() {
	s.mu.Lock()
	s.closed = true
	for _, r := range s.roots {
		windows.SetEvent(r.stop)
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// longName replaces 8.3 short names such as PROGRA~1, which are reported if that
// is what the program making the change has used. It reports false if path does
// not exist, because then there is no way to find out.
func longName(path string) (string, bool) {
	i := strings.IndexByte(path, '~')
	for i >= 0 && (i+1 == len(path) || path[i+1] < '0' || path[i+1] > '9') {
		next := strings.IndexByte(path[i+1:], '~')
		if next < 0 {
			return path, true
		}
		i += 1 + next
	}
	if i < 0 {
		return path, true
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return path, true
	}
	buf := make([]uint16, 1024)
	for {
		n, err := windows.GetLongPathName(p, &buf[0], uint32(len(buf)))
		if err != nil {
			return path, false
		}
		if int(n) <= len(buf) {
			return windows.UTF16ToString(buf[:n]), true
		}
		buf = make([]uint16, n)
	}
}
