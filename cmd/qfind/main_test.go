package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/GuHuiX0/everything/internal/config"
	"github.com/GuHuiX0/everything/internal/engine"
	"github.com/GuHuiX0/everything/internal/search"
)

// cli runs commands with their own settings and index.
type cli struct {
	t    *testing.T
	data string
	root string
}

func setup(t *testing.T) *cli {
	base := t.TempDir()
	c := &cli{t: t, data: filepath.Join(base, "data"), root: filepath.Join(base, "root")}
	c.write("docs", "Quarterly Report.docx")
	c.write("docs", "quarterly.txt")
	c.write("src", "main", "java", "Main.java")
	c.write("node_modules", "ignored.js")
	c.want(exitFound, "init", c.root)
	cfg, err := config.Load(c.data)
	if err != nil {
		t.Fatal(err)
	}
	c.root = cfg.Roots[0] // without short names, which TEMP can contain on Windows
	return c
}

func (c *cli) write(path ...string) {
	c.t.Helper()
	p := filepath.Join(c.root, filepath.Join(path...))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("hello"), 0o600); err != nil {
		c.t.Fatal(err)
	}
}

// do runs a command and returns its output, with the root removed from paths.
func (c *cli) do(args ...string) (code int, stdout, stderr string) {
	c.t.Helper()
	var out, err strings.Builder
	code = run(c.t.Context(), append([]string{"-data", c.data}, args...), strings.NewReader(""), &out, &err)
	return code, c.short(out.String()), c.short(err.String())
}

func (c *cli) short(s string) string {
	return filepath.ToSlash(strings.ReplaceAll(s, c.root+string(filepath.Separator), ""))
}

// want runs a command and checks its exit code. It returns the two outputs.
func (c *cli) want(code int, args ...string) (string, string) {
	c.t.Helper()
	got, out, err := c.do(args...)
	if got != code {
		c.t.Fatalf("%q: exit code %d, want %d\n%s%s", args, got, code, out, err)
	}
	return out, err
}

func TestSearch(t *testing.T) {
	c := setup(t)
	// Only use words here that are not in the path of the temporary directory.
	// The first search has to scan, all others use what it saved.
	for range 2 {
		if out, _ := c.want(exitFound, "quarterly"); out != "docs/quarterly.txt\ndocs/Quarterly Report.docx\n" {
			t.Errorf("got %q", out)
		}
	}
	// Who does not find something has to know that the index can be out of date.
	const old = "The index is from DATE. \"qfind scan\" updates it, \"qfind serve\" keeps it up to date.\n"
	date := regexp.MustCompile(`\d{4}-\d\d-\d\d \d\d:\d\d`)
	for _, tt := range []struct {
		args, out, err string
		code           int
	}{
		{"REP quart", "docs/Quarterly Report.docx\n", "", exitFound},
		{"quarterly -n 1", "docs/quarterly.txt\n", "1 result more, use -n 0 to see all of them.\n", exitFound},
		{"-n 0 quarterly", "docs/quarterly.txt\ndocs/Quarterly Report.docx\n", "", exitFound},
		{"main/java -dirs", "src/main/java/\n", "", exitFound},
		{"-files main/java", "src/main/java/Main.java\n", "", exitFound},
		{"qrtrlyrprt", "docs/Quarterly Report.docx\n", "Nothing contains exactly that. These names are similar.\n" + old, exitFound},
		{"qrtrlyrprt -exact", "", "Nothing found.\n" + old, exitNothing},
		{"ignored.js -exact", "", "Nothing found.\n" + old, exitNothing},
		{"search scan status -exact", "", "Nothing found.\n" + old, exitNothing},
		{"-exact -- -zz", "", "Nothing found.\n" + old, exitNothing},
	} {
		out, err := c.want(tt.code, strings.Fields(tt.args)...)
		if err = date.ReplaceAllString(err, "DATE"); out != tt.out || err != tt.err {
			t.Errorf("%s: got %q and %q, want %q and %q", tt.args, out, err, tt.out, tt.err)
		}
	}
	out, _ := c.want(exitFound, "-l", "Main.java")
	if !regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d +5 B  src/main/java/Main.java\n$`).MatchString(out) {
		t.Errorf("long format: %q", out)
	}
	out, _ = c.want(exitFound, "-json", "Main.java")
	var res search.Result
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Total != 1 || res.Hits[0].Name != "Main.java" {
		t.Errorf("JSON: %v\n%s", err, out)
	}

	// Without anyone watching, changes are found by the next scan.
	c.write("docs", "addition.txt")
	c.want(exitNothing, "addition", "-exact")
	if out, _ := c.want(exitFound, "scan"); !strings.Contains(out, "4 files in 5 folders") || strings.Contains(out, "not finished") {
		t.Errorf("scan: %s", out)
	}
	c.want(exitFound, "addition", "-exact")
	if out, _ := c.want(exitFound, "status"); !strings.Contains(out, "4 files in 5 folders") {
		t.Errorf("status: %s", out)
	}
}

func TestWrongUse(t *testing.T) {
	c := setup(t)
	for args, want := range map[string]string{
		"-nonsense":     "-nonsense",
		"-n x":          "invalid value",
		"status report": "qfind search status report",
		"init":          "there are settings already",
		"1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30 31 32 33": "too many words",
	} {
		if _, err := c.want(exitError, strings.Fields(args)...); !strings.Contains(err, want) {
			t.Errorf("%s: %q, want %q", args, err, want)
		}
	}
	if out, _ := c.want(exitFound, "-h"); !strings.Contains(out, "qfind serve") || !strings.Contains(out, "-json") {
		t.Errorf("help: %s", out)
	}
	if out, _ := c.want(exitFound, "version"); out != "qfind dev\n" {
		t.Errorf("version: %q", out)
	}
	if err := os.WriteFile(filepath.Join(c.data, "config.json"), []byte(`{"rots": []}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.want(exitError, "x"); !strings.Contains(err, "rots") {
		t.Errorf("wrong settings: %q", err)
	}
}

// background runs a command until the test is over or stop is called.
func (c *cli) background(in io.Reader, args ...string) (stdout *bufio.Reader, stop func() int) {
	ctx, cancel := context.WithCancel(c.t.Context())
	r, w := io.Pipe()
	code := make(chan int, 1)
	go func() {
		code <- run(ctx, append([]string{"-data", c.data}, args...), in, w, c.t.Output())
		w.Close()
	}()
	stop = func() int {
		cancel()
		select {
		case n := <-code:
			return n
		case <-time.After(20 * time.Second):
			c.t.Fatal("does not stop")
			return 0
		}
	}
	return bufio.NewReader(r), stop
}

// eventually waits until a search finds something, or until it does not.
func (c *cli) eventually(code int, query string) {
	c.t.Helper()
	for begin := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		got, out, err := c.do("-exact", query)
		if got == code {
			return
		}
		if time.Since(begin) > 20*time.Second {
			c.t.Fatalf("%q: exit code %d, want %d\n%s%s", query, got, code, out, err)
		}
	}
}

// allFound waits until everything that setup creates is in the index.
func (c *cli) allFound() {
	c.t.Helper()
	c.eventually(exitFound, "quarterly")
	c.eventually(exitFound, "Main.java")
}

func TestServe(t *testing.T) {
	c := setup(t)
	stdout, stop := c.background(strings.NewReader(""), "serve")
	page, err := stdout.ReadString('\n')
	if err != nil || !strings.HasPrefix(page, "http://127.0.0.1:") {
		t.Fatal(page, err)
	}
	c.allFound()
	if out, _ := c.want(exitFound, "quarterly"); out != "docs/quarterly.txt\ndocs/Quarterly Report.docx\n" {
		t.Errorf("got %q", out)
	}
	c.write("new", "arrival.txt")
	c.eventually(exitFound, "arrival")
	if err := os.RemoveAll(filepath.Join(c.root, "new")); err != nil {
		t.Fatal(err)
	}
	c.eventually(exitNothing, "arrival")
	if _, err := c.want(exitNothing, "arrival", "-exact"); err != "Nothing found.\n" {
		t.Errorf("messages: %q", err)
	}

	if out, _ := c.want(exitFound, "serve"); out != filepath.ToSlash(page) {
		t.Errorf("second server: %q, want %q", out, page)
	}
	if out, _ := c.want(exitFound, "status"); !strings.Contains(out, strings.TrimSpace(page)) || !strings.Contains(out, "scanned") {
		t.Errorf("status: %s", out)
	}
	out, _ := c.want(exitFound, "status", "-json")
	var st engine.Status
	if err := json.Unmarshal([]byte(out), &st); err != nil || st.Files != 3 || strings.Contains(out, "#") {
		t.Errorf("status: %v\n%s", err, out)
	}
	if _, err := c.want(exitError, "scan"); !strings.Contains(err, "already running") {
		t.Errorf("scan: %s", err)
	}
	if code := stop(); code != exitFound {
		t.Errorf("exit code %d", code)
	}
	if _, err := os.Stat(filepath.Join(c.data, "server.json")); err == nil {
		t.Error("address of the server was left behind")
	}
	c.want(exitFound, "quarterly")
}

func TestInteractive(t *testing.T) {
	c := setup(t)
	for _, own := range []bool{true, false} {
		t.Run(fmt.Sprintf("own=%v", own), func(t *testing.T) {
			if !own {
				stdout, stop := c.background(strings.NewReader(""), "serve")
				stdout.ReadString('\n')
				defer stop()
			}
			c.t = t
			r, in := io.Pipe()
			stdout, stop := c.background(r)
			ask := func(line, want string) {
				t.Helper()
				fmt.Fprintln(in, line)
				got, err := stdout.ReadString('\n')
				if got = c.short(got); err != nil || !strings.HasPrefix(got, want) {
					t.Fatalf("%s: %q, %v, want %q", line, got, err, want)
				}
			}
			ask(":page", "http://127.0.0.1:")
			c.allFound()
			ask("quart rep", "docs/Quarterly Report.docx")
			ask("  \n:nonsense\nMain.java", "src/main/java/Main.java") // only the last prints something
			if own {
				fmt.Fprintln(in, ":quit")
			}
			if code := stop(); code != exitFound {
				t.Errorf("exit code %d", code)
			}
		})
	}
}

func TestPrint(t *testing.T) {
	for n, want := range map[int]string{0: "0 files", 1: "1 file", 999: "999 files", 1000: "1,000 files", 1234567: "1,234,567 files"} {
		if got := count(n, "file"); got != want {
			t.Errorf("count(%d) = %q, want %q", n, got, want)
		}
	}
	for n, want := range map[int64]string{
		0: "0 B", 1023: "1023 B", 1024: "1.0 KB", 1536: "1.5 KB", 10189: "10 KB", 10 << 10: "10 KB",
		1023 << 10: "1.0 MB", 1 << 20: "1.0 MB", 5 << 30: "5.0 GB", 1<<63 - 1: "8.0 EB",
	} {
		if got := fileSize(n); got != want {
			t.Errorf("fileSize(%d) = %q, want %q", n, got, want)
		}
	}
	const evil = "/x/\x1b]0;title\x07\x9b31m\r\nname ü.txt"
	for terminal, want := range map[bool]string{true: "/x/\ufffd]0;title\ufffd\ufffd31m\ufffd\ufffdname ü.txt\n", false: evil + "\n"} {
		var b strings.Builder
		p := printer{w: &b, terminal: terminal}
		p.result(search.Result{Hits: []search.Hit{{Path: strings.ToValidUTF8(evil, "\u009b")}}})
		if got := strings.ToValidUTF8(b.String(), "?"); got != strings.ReplaceAll(want, "\x9b", "\u009b") {
			t.Errorf("terminal %v: %q, want %q", terminal, got, want)
		}
	}
}
