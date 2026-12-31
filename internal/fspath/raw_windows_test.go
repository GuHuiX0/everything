package fspath

import "testing"

func TestRaw(t *testing.T) {
	for in, want := range map[string]string{
		`C:\Users\kim\notes.`: `\\?\C:\Users\kim\notes.`,
		`D:\`:                 `\\?\D:\`,
		`\\server\share\x`:    `\\?\UNC\server\share\x`,
		`\\?\Volume{0-0}\x`:   `\\?\Volume{0-0}\x`,
	} {
		if got := Raw(in); got != want {
			t.Errorf("Raw(%q) = %q, want %q", in, got, want)
		}
	}
}
