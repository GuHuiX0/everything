package scanner

import (
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/windows"

	"github.com/GuHuiX0/everything/internal/fspath"
)

// openDir opens a directory for listing. Unlike os.Open it shares delete
// access: without that, somebody deleting or renaming the directory at the
// wrong moment would be told that it is in use.
func openDir(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(fspath.Raw(path))
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := windows.CreateFile(p, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// classify decides whether something is indexed and whether it is descended
// into, based on its reparse point and cloud attributes.
//
// Being a reparse point is not enough to skip a directory: with OneDrive's
// "Files On-Demand" every synchronised folder is one, often including Documents
// and Desktop. What has to be skipped are the kinds that stand for another
// place, i.e. symbolic links, junctions and mount points. The os package does
// not report those as directories even though the attribute is set.
func classify(fi fs.FileInfo) (keep, descend bool) {
	mode := fi.Mode()
	if mode.IsRegular() {
		return true, false
	}
	if mode&fs.ModeSymlink != 0 {
		return false, false
	}
	var attrs uint32
	if d, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		attrs = d.FileAttributes
	}
	if attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 && !fi.IsDir() {
		return false, false
	}
	// "Recall on open" marks a directory whose contents are not on this
	// machine. Listing it would make the cloud provider download them.
	return true, fi.IsDir() && attrs&windows.FILE_ATTRIBUTE_RECALL_ON_OPEN == 0
}
