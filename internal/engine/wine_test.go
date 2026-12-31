//go:build windows

package engine

import "golang.org/x/sys/windows"

// underWine is true if these tests do not run on real Windows. Wine reports
// changes in a renamed directory under its old name.
func underWine() bool {
	return windows.NewLazySystemDLL("ntdll.dll").NewProc("wine_get_version").Find() == nil
}
