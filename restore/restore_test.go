package main

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

// go test ./restore -update
var update = flag.Bool("update", false, "write gitingest.txt again, with the files of the last commit")

// TestIngest checks the file in this folder. It may be older than the others.
func TestIngest(t *testing.T) {
	if *update {
		create(t)
	}
	if _, err := os.Stat("gitingest.txt"); errors.Is(err, fs.ErrNotExist) {
		t.Skip("this folder was restored, gitingest.txt does not contain itself")
	}
	dir := filepath.Join(t.TempDir(), "everything")
	var out strings.Builder
	if err := run([]string{"gitingest.txt", dir}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "The checksum is right.") || strings.Contains(out.String(), "Not contained") {
		t.Error(out.String())
	}
	// gitingest itself leaves out most of these.
	for _, name := range []string{
		".gitignore", "go.mod", "go.sum", "cmd/qfind/main.go", "cmd/qfind/app.manifest", "cmd/qfind/rsrc_windows_amd64.syso",
		"internal/server/page/icon.svg", "restore/restore.go",
	} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err != nil || fi.Size() == 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// create writes gitingest.txt.
func create(t *testing.T) {
	cmd := exec.Command("git", "-c", "core.autocrlf=false", "archive", "--format=tar", "HEAD")
	cmd.Dir = ".." // or it would only contain this folder
	cmd.Stderr = t.Output()
	archive, err := cmd.Output()
	if err != nil {
		t.Fatal("this needs a Git repository: ", err)
	}
	var files []file
	var commit, repo string
	for r := tar.NewReader(bytes.NewReader(archive)); ; {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			commit = h.PAXRecords["comment"]
		}
		if h.Typeflag != tar.TypeReg || h.Name == "restore/gitingest.txt" {
			continue
		}
		data, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == "go.mod" {
			repo = string(regexp.MustCompile(`(?m)^module github\.com/(.+)$`).FindSubmatch(data)[1])
		}
		files = append(files, file{h.Name, data})
	}
	text := ingest(repo, commit, files)
	if _, got, _, err := parse(text); err != nil || !reflect.DeepEqual(got, files) {
		t.Fatal("this cannot be restored, does a file contain a heading? ", err)
	}
	if err := os.WriteFile("gitingest.txt", []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d files of commit %.7s", len(files), commit)
}

// ingest writes files in the format of gitingest, with two additions: there is a
// checksum, and the contents of binary files are included.
func ingest(repo, commit string, files []file) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Repository: %s\nCommit: %s\nFiles analyzed: %d\nSHA-256: %s\n\n", repo, commit, len(files), checksum(files))
	b.WriteString("To get the files back, put restore.go into the same folder and run: go run restore.go\n\n")
	fmt.Fprintf(&b, "Directory structure:\n└── %s/\n", repo[strings.LastIndex(repo, "/")+1:])
	outline(&b, files, "", "    ")
	for _, f := range files {
		line := strings.Repeat("=", 48)
		fmt.Fprintf(&b, "\n%s\nFILE: %s\n%[1]s\n", line, f.path)
		switch {
		case len(f.data) == 0:
			b.WriteString(emptyFile)
		case utf8.Valid(f.data) && !bytes.ContainsAny(f.data, "\x00\r") && bytes.HasSuffix(f.data, []byte("\n")):
			b.Write(f.data)
		default:
			b.WriteString(base64File)
			for s := base64.StdEncoding.EncodeToString(f.data); s != ""; {
				n := min(76, len(s))
				b.WriteString(s[:n] + "\n")
				s = s[n:]
			}
		}
		b.WriteString("\n\n")
	}
	return b.String()
}

// outline draws the tree of folders below dir. The files have to be sorted.
func outline(b *strings.Builder, files []file, dir, indent string) {
	for len(files) > 0 {
		name, _, isDir := strings.Cut(files[0].path[len(dir):], "/")
		n := 1
		if isDir {
			name += "/"
			for n < len(files) && strings.HasPrefix(files[n].path, dir+name) {
				n++
			}
		}
		branch, below := "├── ", "│   "
		if n == len(files) {
			branch, below = "└── ", "    "
		}
		b.WriteString(indent + branch + name + "\n")
		if isDir {
			outline(b, files[:n], dir+name, indent+below)
		}
		files = files[n:]
	}
}

var samples = []file{
	{".hidden", []byte("a\n")},
	{"a/b/ünï cöde.go", []byte("package b\n\n\n// tab\tand trailing space \n")},
	{"a/empty.txt", nil},
	{"a/icon.bin", []byte("\x00\x01\xff\r\n\xfe")},
	{"a/large.bin", bytes.Repeat([]byte{0, 1, 2, 3, 0xff}, 99)},
	{"a/no newline.txt", []byte("last line")},
	{"b/newlines.txt", []byte("\n\nx\n\n\n\n")},
	{"b/windows.txt", []byte("a\r\nb\r\n")},
	{"c.txt", []byte("the end\n")},
}

// restored runs the program and returns the files it created.
func restored(t *testing.T, text string) (files []file, out string, err error) {
	t.Helper()
	dir := t.TempDir()
	source, target := filepath.Join(dir, "ingest.txt"), filepath.Join(dir, "new", "folder")
	if err := os.WriteFile(source, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	err = run([]string{source, target}, &b)
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		if d.IsDir() || path == source {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(data) == 0 {
			data = nil
		}
		rel, _ := filepath.Rel(target, path)
		files = append(files, file{filepath.ToSlash(rel), data})
		return nil
	})
	return files, b.String(), err
}

func TestRestore(t *testing.T) {
	text := ingest("me/project", "0123456789", samples)
	windows := strings.ReplaceAll(text, "\n", "\r\n")
	wide := []byte("\xff\xfe")
	for _, u := range utf16.Encode([]rune(windows)) {
		wide = binary.LittleEndian.AppendUint16(wide, u)
	}
	for name, text := range map[string]string{
		"original":               text,
		"Windows line ends":      windows,
		"byte order mark":        "\ufeff" + windows,
		"UTF-16":                 string(wide),
		"no newlines at the end": strings.TrimRight(text, "\n"),
		"more newlines":          text + "\n\n",
	} {
		files, out, err := restored(t, text)
		if err != nil || !reflect.DeepEqual(files, samples) {
			t.Errorf("%s: %v\ngot  %q\nwant %q", name, err, files, samples)
		}
		if !strings.Contains(out, "9 files restored") || !strings.Contains(out, "commit 0123456 of me/project") {
			t.Errorf("%s: %s", name, out)
		}
	}
	for _, want := range []string{"└── project/\n    ├── .hidden\n    ├── a/\n    │   ├── b/\n    │   │   └── ünï cöde.go\n", "    └── c.txt\n\n="} {
		if !strings.Contains(text, want) {
			t.Errorf("%q is missing in\n%s", want, text)
		}
	}
}

// TestDamaged makes sure that nothing is written rather than something wrong.
func TestDamaged(t *testing.T) {
	text := ingest("me/project", "0123456789", samples)
	for name, text := range map[string]string{
		"changed":       strings.Replace(text, "package b", "package c", 1),
		"tabs replaced": strings.Replace(text, "\t", "    ", 1),
		"cut off":       text[:len(text)-60],
		"file missing":  text[:strings.LastIndex(text, "\n====")-51],
		"base64":        strings.Replace(text, base64File, base64File+"!", 1),
		"web page":      "<!DOCTYPE html><html></html>",
		"nothing":       "",
	} {
		if files, _, err := restored(t, text); err == nil || files != nil {
			t.Errorf("%s: %v, %d files", name, err, len(files))
		}
	}
}

func TestUnsafe(t *testing.T) {
	names := []string{"../x", "a/../../x", "/x", "a/x/../../../y"}
	if filepath.Separator == '\\' {
		names = append(names, `C:\x`, `C:x`, `..\x`, `\x`, `\\server\share\x`, "NUL", "a/x:stream")
	}
	for _, name := range names {
		text := ingest("me/project", "0123456789", []file{{"a", []byte("a\n")}, {name, []byte("x\n")}})
		if files, _, err := restored(t, text); err == nil || files != nil {
			t.Errorf("%s: %v, %q", name, err, files)
		}
	}

	// What is there already stays as it is.
	dir := t.TempDir()
	source, mine := filepath.Join(dir, "ingest.txt"), filepath.Join(dir, "target", "c.txt")
	err := errors.Join(os.Mkdir(filepath.Dir(mine), 0o700), os.WriteFile(mine, []byte("mine"), 0o600),
		os.WriteFile(source, []byte(ingest("me/project", "0123456789", samples)), 0o600))
	if err != nil {
		t.Fatal(err)
	}
	if err := run([]string{source, filepath.Dir(mine)}, io.Discard); err == nil || !strings.Contains(err.Error(), "is not empty") {
		t.Error(err)
	}
	if b, err := os.ReadFile(mine); err != nil || string(b) != "mine" {
		t.Errorf("%q, %v", b, err)
	}
	if err := errors.Join(os.Remove(mine), run([]string{source, filepath.Dir(mine)}, io.Discard)); err != nil {
		t.Error("an empty folder: ", err)
	}
	if err := run([]string{"-h"}, io.Discard); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Error(err)
	}
}

// TestOriginal uses the output of gitingest 0.3.1.
func TestOriginal(t *testing.T) {
	line := strings.Repeat("=", 48) + "\n"
	text := "Directory structure:\n└── project/\n    ├── README.md\n    ├── empty.txt\n    ├── icon.png\n    ├── link -> README.md\n    └── x/\n" +
		"        └── main.go\n\n" +
		line + "FILE: README.md\n" + line + "# Hello\n\n\n\n" +
		line + "FILE: empty.txt\n" + line + "[Empty file]\n\n\n" +
		line + "FILE: icon.png\n" + line + "[Binary file]\n\n\n" +
		line + "SYMLINK: link -> README.md\n" + line + "\n\n\n" +
		line + "FILE: x/main.go\n" + line + "package main\n\n\n"
	files, out, err := restored(t, text)
	want := []file{{"README.md", []byte("# Hello\n")}, {"empty.txt", nil}, {"x/main.go", []byte("package main\n")}}
	if err != nil || !reflect.DeepEqual(files, want) {
		t.Errorf("%v\ngot  %q\nwant %q", err, files, want)
	}
	if !strings.Contains(out, "no checksum") || !strings.Contains(out, "Not contained: icon.png, link -> README.md\n") {
		t.Error(out)
	}
}
