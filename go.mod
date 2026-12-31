module github.com/GuHuiX0/everything

go 1.25.0

// Direct dependencies are limited to the three approved lines:
// fsnotify 1.9.x, modernc.org/sqlite 1.47.x and x/sys 0.43.x.
// Everything marked "indirect" is pulled in by modernc.org/sqlite; its libc
// version must stay exactly the one sqlite was generated against.
require (
	github.com/fsnotify/fsnotify v1.9.0
	golang.org/x/sys v0.43.0
	modernc.org/sqlite v1.47.0
)

require (
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v1.0.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	modernc.org/libc v1.70.0 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
)
