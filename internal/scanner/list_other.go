//go:build !windows

package scanner

import (
	"io/fs"
	"os"
)

func openDir(path string) (*os.File, error) { return os.Open(path) }

func classify(fi fs.FileInfo) (keep, descend bool) {
	return fi.Mode()&fs.ModeSymlink == 0, fi.IsDir()
}
