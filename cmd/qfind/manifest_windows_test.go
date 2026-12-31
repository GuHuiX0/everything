package main

import (
	"bytes"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// TestManifest asks Windows for the manifest of the running program. The linker
// puts it into the test in the same way as into the real one.
func TestManifest(t *testing.T) {
	want, err := os.ReadFile("app.manifest")
	if err != nil {
		t.Fatal(err)
	}
	info, err := windows.FindResource(0, windows.CREATEPROCESS_MANIFEST_RESOURCE_ID, windows.RT_MANIFEST)
	if err != nil {
		t.Fatal(err)
	}
	got, err := windows.LoadResourceData(0, info)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("got %q, %v", got, err)
	}
}
