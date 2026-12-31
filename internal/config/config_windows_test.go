package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"golang.org/x/sys/windows"
)

// TestShortNames checks that 8.3 names, which %TEMP% often contains, end up as
// the names that are found on the disk.
func TestShortNames(t *testing.T) {
	const name = "first.lastname14" // short form has a digit after the ~, under Wine as well
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, name), 0o700); err != nil {
		t.Fatal(err)
	}
	long, err := windows.UTF16PtrFromString(filepath.Join(base, name))
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, 1024)
	n, err := windows.GetShortPathName(long, &buf[0], uint32(len(buf)))
	if err != nil {
		t.Fatal(err)
	}
	short := filepath.Join(base, filepath.Base(windows.UTF16ToString(buf[:n])))
	t.Setenv("QFIND_TEST", short)

	c, err := load(t, `{"roots": ["%QFIND_TEST%", "%QFIND_TEST%/../`+name+`"], "ignore": ["%QFIND_TEST%"]}`)
	if err != nil || len(c.Roots) != 1 || filepath.Base(c.Roots[0]) != name || !reflect.DeepEqual(c.Ignore, c.Roots) {
		t.Errorf("%s: roots %q, ignore %q, %v", short, c.Roots, c.Ignore, err)
	}
}
