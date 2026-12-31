// Command winres wraps app.manifest from the current directory in object files,
// which the Go linker puts into a program just because of their names:
// rsrc_windows_amd64.syso and so on.
//
// This is usually done by a resource compiler. Here it takes no more than a few
// lines, needs no additional software, and always gives the same result, so a
// test can make sure that the files in the repository are what they should be.
package main

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"os"
)

// machines are the supported processors with the type of a relocation that
// stands for an address relative to the beginning of the program.
var machines = map[string]struct{ id, reloc uint16 }{
	"amd64": {pe.IMAGE_FILE_MACHINE_AMD64, 0x0003}, // IMAGE_REL_AMD64_ADDR32NB
	"arm64": {pe.IMAGE_FILE_MACHINE_ARM64, 0x0002}, // IMAGE_REL_ARM64_ADDR32NB
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "winres:", err)
		os.Exit(1)
	}
}

func run() error {
	manifest, err := os.ReadFile("app.manifest")
	if err != nil {
		return err
	}
	for arch := range machines {
		if err := os.WriteFile(name(arch), object(arch, manifest), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func name(arch string) string { return "rsrc_windows_" + arch + ".syso" }

// object returns an object file for the linker with nothing but a manifest.
func object(arch string, manifest []byte) []byte {
	type u32 = uint32
	const (
		rtManifest = 24     // type of the resource
		id         = 1      // where Windows looks for the manifest of a program
		language   = 0x0409 // US English, by convention

		subdir   = 1 << 31 // marks the offset of a directory
		dirSize  = 16 + 8  // a directory with one entry
		dataAt   = 3 * dirSize
		textAt   = dataAt + 16
		headSize = 20 + 40 // file and section header
	)
	// Resources are a tree of three levels: type, identifier, language. All
	// offsets are relative to the start of the section, except for the one of
	// the text. The linker has to turn that into an address.
	var section bytes.Buffer
	put(&section,
		[4]u32{3: 1 << 16}, [2]u32{rtManifest, subdir | dirSize}, // 1<<16: one entry with a number, none with a name
		[4]u32{3: 1 << 16}, [2]u32{id, subdir | 2*dirSize},
		[4]u32{3: 1 << 16}, [2]u32{language, dataAt},
		[4]u32{textAt, u32(len(manifest))},
		manifest,
	)
	for section.Len()%8 != 0 {
		section.WriteByte(0)
	}

	size := u32(section.Len())
	rsrc := [8]uint8{'.', 'r', 's', 'r', 'c'}
	var file bytes.Buffer
	put(&file,
		pe.FileHeader{Machine: machines[arch].id, NumberOfSections: 1, NumberOfSymbols: 1, PointerToSymbolTable: headSize + size + 10},
		pe.SectionHeader32{
			Name: rsrc, SizeOfRawData: size, PointerToRawData: headSize, PointerToRelocations: headSize + size, NumberOfRelocations: 1,
			Characteristics: pe.IMAGE_SCN_CNT_INITIALIZED_DATA | pe.IMAGE_SCN_MEM_READ,
		},
		section.Bytes(),
		pe.Reloc{VirtualAddress: dataAt, SymbolTableIndex: 0, Type: machines[arch].reloc},
		pe.COFFSymbol{Name: rsrc, SectionNumber: 1, StorageClass: 3}, // the section itself
		u32(4), // size of the string table, which is empty
	)
	return file.Bytes()
}

func put(b *bytes.Buffer, values ...any) {
	for _, v := range values {
		if err := binary.Write(b, binary.LittleEndian, v); err != nil {
			panic(err) // a type without a fixed size
		}
	}
}
