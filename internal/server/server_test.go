package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GuHuiX0/everything/internal/engine"
	"github.com/GuHuiX0/everything/internal/search"
)

// fake is a Backend that remembers the last request.
type fake struct {
	query string
	opt   search.Options
	err   error
}

var answer = search.Result{
	Hits: []search.Hit{
		{Path: "/x/<b>&.txt", Name: "<b>&.txt", Size: 5, MTime: time.Unix(1_700_000_000, 0).UTC(), Score: 9},
		{Path: "/x", Name: "x", IsDir: true, MTime: time.Unix(1, 0).UTC()},
	},
	Total: 3, Fuzzy: true, Took: 42,
}

var status = engine.Status{
	Files: 7, Dirs: 2, Watch: "fsnotify", Current: time.Unix(1_700_000_000, 0).UTC(),
	Roots: []engine.RootStatus{{Path: "/x", Online: true, Took: time.Second}},
}

func (f *fake) Search(_ context.Context, query string, opt search.Options) (search.Result, error) {
	f.query, f.opt = query, opt
	return answer, f.err
}

func (f *fake) Status(context.Context) (engine.Status, error) { return status, f.err }

func start(t *testing.T, b Backend) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Start("127.0.0.1:0", dir, b, slog.New(slog.NewTextHandler(t.Output(), nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
}

func TestClient(t *testing.T) {
	// Requests must not go through a proxy.
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "ALL_PROXY"} {
		t.Setenv(name, "http://127.0.0.1:1")
	}
	f := &fake{}
	s, dir := start(t, f)
	c, err := Dial(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.URL() != s.URL() {
		t.Errorf("client has %s, server %s", c.URL(), s.URL())
	}
	for _, opt := range []search.Options{
		{},
		{Limit: 5, Kind: search.Files},
		{Limit: math.MaxInt, Kind: search.Dirs, NoFuzzy: true},
	} {
		const query = `a+b & "c d" 100% ü\x`
		res, err := c.Search(t.Context(), query, opt)
		if err != nil || !reflect.DeepEqual(res, answer) {
			t.Errorf("got %+v, %v", res, err)
		}
		if f.query != query || f.opt != opt {
			t.Errorf("server was asked for %q %+v, want %q %+v", f.query, f.opt, query, opt)
		}
	}
	if st, err := c.Status(t.Context()); err != nil || !reflect.DeepEqual(st, status) {
		t.Errorf("got %+v, %v", st, err)
	}
	for _, want := range []error{search.ErrTooLong, errors.New("something else")} {
		f.err = want
		if _, err := c.Search(t.Context(), "x", search.Options{}); err == nil || err.Error() != want.Error() {
			t.Errorf("got %v, want %v", err, want)
		}
	}
}

func TestLifetime(t *testing.T) {
	s, dir := start(t, &fake{})
	path := filepath.Join(dir, "server.json")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("others may read the token: %v", fi.Mode())
	}
	old, _ := os.ReadFile(path)
	if err := s.Close(); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("file is still there: %v", err)
	}
	if _, err := Dial(t.Context(), dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("connected to nothing: %v", err)
	}
	// What a killed process leaves behind. Anyone may be able to read this.
	if err := os.WriteFile(path, old, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Dial(t.Context(), dir); err == nil {
		t.Error("connected to a server that is gone")
	}
	again, err := Start("127.0.0.1:0", dir, &fake{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if fi, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("permissions of the old file were kept: %v %v", fi.Mode(), err)
	}
	if again.info.Token == s.info.Token || len(again.info.Token) < 26 {
		t.Errorf("token %q after %q", again.info.Token, s.info.Token)
	}
	if _, err := Start("127.0.0.1:0", filepath.Join(dir, "missing"), &fake{}, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("started although nobody can find out about it")
	}
}

func TestAccess(t *testing.T) {
	const addr, token = "127.0.0.1:4321", "SECRET"
	f := &fake{}
	h := handler(f, addr, token)
	for _, tt := range []struct {
		method, host, path, auth string
		code                     int
	}{
		{"GET", addr, "/api/search?q=x", "Bearer SECRET", 200},
		{"GET", "localhost:4321", "/api/status", "Bearer SECRET", 200},
		{"GET", addr, "/", "", 200},
		{"GET", addr, "/app.js", "", 200},
		{"GET", addr, "/missing", "", 404},
		{"GET", addr, "/api/other", "Bearer SECRET", 404},

		{"GET", addr, "/api/search?q=x", "", 401},
		{"GET", addr, "/api/search?q=x", "SECRET", 401},
		{"GET", addr, "/api/search?q=x", "Bearer secret", 401},
		{"GET", addr, "/api/search?q=x&token=SECRET", "", 401},
		{"GET", addr, "/api/status", "Bearer ", 401},
		{"GET", addr, "/api/other", "", 401},

		{"GET", "evil.example", "/api/search?q=x", "Bearer SECRET", 403},
		{"GET", "evil.example:4321", "/", "", 403},
		{"GET", "127.0.0.1", "/", "", 403},
		{"GET", "127.0.0.1:4321.evil.example", "/", "", 403},

		{"POST", addr, "/api/search?q=x", "Bearer SECRET", 405},
		{"OPTIONS", addr, "/api/search?q=x", "", 405}, // a browser asks this way for other sites
		{"DELETE", addr, "/", "", 405},
	} {
		f.query = ""
		r := httptest.NewRequest(tt.method, tt.path, nil)
		r.Host = tt.host
		if tt.auth != "" {
			r.Header.Set("Authorization", tt.auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tt.code {
			t.Errorf("%s %s%s with %q: %d, want %d", tt.method, tt.host, tt.path, tt.auth, w.Code, tt.code)
		}
		if w.Code != 200 && f.query != "" {
			t.Errorf("%s %s%s with %q: searched anyway", tt.method, tt.host, tt.path, tt.auth)
		}
		for _, name := range []string{"Content-Security-Policy", "X-Content-Type-Options", "Referrer-Policy"} {
			if w.Header().Get(name) == "" {
				t.Errorf("%s: no %s", tt.path, name)
			}
		}
		if strings.HasPrefix(tt.path, "/api/") && w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: may be cached", tt.path)
		}
		if v := w.Header().Get("Access-Control-Allow-Origin"); v != "" {
			t.Errorf("other sites are allowed: %s", v)
		}
	}
}

func TestParameters(t *testing.T) {
	f := &fake{}
	h := handler(f, "example.com", "T")
	get := func(query string) (int, string) {
		r := httptest.NewRequest("GET", "/api/search?"+query, nil)
		r.Header.Set("Authorization", "Bearer T")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		b, _ := io.ReadAll(w.Body)
		return w.Code, string(b)
	}
	for query, want := range map[string]search.Options{
		"q=x":                  {},
		"q=x&limit=0":          {Limit: math.MaxInt},
		"q=x&limit=7&kind=":    {Limit: 7},
		"q=x&kind=files":       {Kind: search.Files},
		"q=x&kind=dirs":        {Kind: search.Dirs},
		"q=x&exact=1&unused=1": {NoFuzzy: true},
	} {
		if code, body := get(query); code != 200 || f.opt != want || f.query != "x" || !json.Valid([]byte(body)) {
			t.Errorf("%s: %d %s, asked for %+v, want %+v", query, code, body, f.opt, want)
		}
	}
	for _, query := range []string{"limit=x", "limit=-1", "limit=1e3", "kind=Files"} {
		if code, body := get(query); code != http.StatusBadRequest || !strings.Contains(body, `"error"`) {
			t.Errorf("%s: %d %s", query, code, body)
		}
	}
}

// TestPage makes sure that the page works with its own security policy and
// loads nothing from elsewhere.
func TestPage(t *testing.T) {
	files, err := page.ReadDir("page")
	if err != nil || len(files) < 4 {
		t.Fatal(files, err)
	}
	for _, f := range files {
		b, err := page.ReadFile("page/" + f.Name())
		if err != nil {
			t.Fatal(err)
		}
		s := strings.ReplaceAll(string(b), "http://www.w3.org/2000/svg", "") // a name, not an address
		for _, bad := range []string{"http:", "https:", "innerHTML", "eval(", "<script>", "<style", " style=", " onclick="} {
			if strings.Contains(s, bad) {
				t.Errorf("%s contains %q", f.Name(), bad)
			}
		}
	}
}
