// Command restore turns gitingest.txt back into the files it was made from. Put
// both into the same folder and run, on any system with Go:
//
//	go run restore.go
//
// This creates the folder "everything". Both names can be chosen:
//
//	go run restore.go Downloads\gitingest.txt D:\Projects\qfind
//
// It uses only Go's standard library, writes only into the new folder, never
// replaces a file, and starts no other program.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf16"
)

// What gitingest writes instead of the contents of some files. The last one is
// our own addition, it is followed by the contents.
const (
	emptyFile  = "[Empty file]"
	binaryFile = "[Binary file]"
	base64File = "[Binary file, base64]\n"
)

// heading comes before each file.
var heading = regexp.MustCompile(`(?m)^={48}\n(FILE|SYMLINK): (.+)\n={48}\n`)

type file struct {
	path string // with slashes
	data []byte
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "restore:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	source, target := "gitingest.txt", "everything"
	if len(args) > 2 || len(args) > 0 && strings.HasPrefix(args[0], "-") {
		return errors.New("usage: go run restore.go [gitingest.txt [new folder]]")
	}
	if len(args) > 0 {
		source = args[0]
	}
	if len(args) > 1 {
		target = args[1]
	}
	raw, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	head, files, absent, err := parse(decode(raw))
	if err != nil {
		return fmt.Errorf("%s: %w", source, err)
	}
	sum := field(head, "SHA-256")
	if sum != "" && sum != checksum(files) {
		return fmt.Errorf("%s was changed or cut off on the way, so nothing was restored; "+
			"download the file itself (on GitHub: \"Download raw file\") instead of copying its text", source)
	}
	if target, err = filepath.Abs(target); err != nil {
		return err
	}
	if err := write(target, files); err != nil {
		return err
	}

	fmt.Fprintf(out, "%d files restored to %s\n", len(files), target)
	if sum != "" {
		fmt.Fprintf(out, "The checksum is right. This is commit %.7s of %s.\n", field(head, "Commit"), field(head, "Repository"))
	} else {
		fmt.Fprintln(out, "There is no checksum in this file, so something may be missing: gitingest leaves out some kinds of files.")
	}
	if len(absent) > 0 {
		fmt.Fprintf(out, "Not contained: %s\nIf these are .syso files, this creates them: go generate ./cmd/qfind\n", strings.Join(absent, ", "))
	}
	fmt.Fprintf(out, "\nTo build the program:\n\n  cd \"%s\"\n  go build -trimpath -ldflags \"-s -w\" -o qfind.exe ./cmd/qfind\n", target)
	return nil
}

// decode undoes what browsers, editors and PowerShell do to a text on the way: a
// byte order mark, UTF-16, and Windows line ends.
func decode(b []byte) string {
	if bytes.HasPrefix(b, []byte("\xff\xfe")) {
		u := make([]uint16, len(b)/2-1)
		for i := range u {
			u[i] = binary.LittleEndian.Uint16(b[2+2*i:])
		}
		b = []byte(string(utf16.Decode(u)))
	}
	b = bytes.TrimPrefix(b, []byte("\ufeff"))
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

// parse returns what comes before the first file, the files, and the names of
// those whose contents are not there.
func parse(text string) (head string, files []file, absent []string, err error) {
	at := heading.FindAllStringSubmatchIndex(text, -1)
	if len(at) == 0 {
		return "", nil, nil, errors.New("there are no files in it; is it a web page instead of the file itself?")
	}
	for i, m := range at {
		kind, path, body := text[m[2]:m[3]], text[m[4]:m[5]], text[m[1]:]
		if i+1 < len(at) {
			// There are three newlines between a file and the next heading.
			body = strings.TrimSuffix(text[m[1]:at[i+1][0]], "\n\n\n")
		} else {
			// Nobody knows how many are left at the very end.
			body = strings.TrimRight(body, "\n") + "\n"
		}
		// Do not let anything out of the new folder.
		if !filepath.IsLocal(filepath.FromSlash(path)) {
			return "", nil, nil, fmt.Errorf("%q is not a valid name", path)
		}
		data := []byte(body)
		switch content := strings.TrimSuffix(body, "\n"); {
		case kind == "SYMLINK", content == binaryFile:
			absent = append(absent, path)
			continue
		case content == emptyFile:
			data = nil
		case strings.HasPrefix(body, base64File):
			// The decoder ignores newlines.
			if data, err = base64.StdEncoding.DecodeString(body[len(base64File):]); err != nil {
				return "", nil, nil, fmt.Errorf("%s: %w", path, err)
			}
		}
		files = append(files, file{path, data})
	}
	return text[:at[0][0]], files, absent, nil
}

// field returns a value such as "Commit: 1234567" from the head of the text.
func field(head, name string) string {
	m := regexp.MustCompile(`(?m)^` + name + `: (.+)$`).FindStringSubmatch(head)
	if m == nil {
		return ""
	}
	return m[1]
}

// checksum covers the names and contents of all files.
func checksum(files []file) string {
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%s %d\n", f.path, len(f.data))
		h.Write(f.data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// write creates the files in a folder that is new or empty.
func write(target string, files []file) error {
	old, err := os.ReadDir(target)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(old) > 0 {
		return fmt.Errorf("%s is not empty, choose another folder or delete it first", target)
	}
	for _, f := range files {
		path := filepath.Join(target, filepath.FromSlash(f.path))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		w, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		_, err = w.Write(f.data)
		if err = errors.Join(err, w.Close()); err != nil {
			return err
		}
	}
	return nil
}
