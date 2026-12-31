package main

import (
	"bytes"
	"debug/pe"
	"encoding/xml"
	"os"
	"testing"
)

const dir = "../../cmd/qfind/"

func TestUpToDate(t *testing.T) {
	manifest, err := os.ReadFile(dir + "app.manifest")
	if err != nil {
		t.Fatal(err)
	}
	for arch, m := range machines {
		b, err := os.ReadFile(dir + name(arch))
		if err != nil || !bytes.Equal(b, object(arch, manifest)) {
			t.Errorf("%s does not match app.manifest, run: go generate ./cmd/qfind (%v)", name(arch), err)
			continue
		}
		f, err := pe.NewFile(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		if f.Machine != m.id || len(f.Sections) != 1 || len(f.Symbols) != 1 || len(f.Sections[0].Relocs) != 1 {
			t.Errorf("%s: %+v", name(arch), f)
		}
	}
}

// TestRights makes sure that the program never asks for administrator rights.
func TestRights(t *testing.T) {
	b, err := os.ReadFile(dir + "app.manifest")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Levels []struct {
			Level    string `xml:"level,attr"`
			UIAccess string `xml:"uiAccess,attr"`
		} `xml:"urn:schemas-microsoft-com:asm.v3 trustInfo>security>requestedPrivileges>requestedExecutionLevel"`
	}
	if err := xml.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Levels) != 1 || m.Levels[0].Level != "asInvoker" || m.Levels[0].UIAccess != "false" {
		t.Errorf("got %+v", m)
	}
}
