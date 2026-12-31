// Package server offers the index over HTTP to programs on the same machine: the
// command line tool and a search page for the browser.
//
// A loopback address can be reached by everything on the machine, including
// other users and any web page that is open in a browser. So whoever asks for
// data needs a random token, which is a new one every time the server starts and
// is kept in a file in the user's data directory. The page itself holds no
// secrets. It gets the token from the fragment of its address, a part that
// browsers do not send.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/GuHuiX0/everything/internal/engine"
	"github.com/GuHuiX0/everything/internal/search"
)

//go:embed page
var page embed.FS

// Backend answers the requests. It is implemented by engine.Engine and, for
// another process, by Client.
type Backend interface {
	Search(ctx context.Context, query string, opt search.Options) (search.Result, error)
	Status(ctx context.Context) (engine.Status, error)
}

// Server is a running HTTP server.
type Server struct {
	info info
	path string // of the file with info
	http http.Server
	done chan struct{}
}

// info is what a client needs to know. It is stored in server.json.
type info struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

func infoPath(dataDir string) string { return filepath.Join(dataDir, "server.json") }

// Start listens on a loopback address, which the caller has checked, and tells
// clients about it through a file in dataDir.
func Start(addr, dataDir string, b Backend, log *slog.Logger) (*Server, error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{
		info: info{Addr: l.Addr().String(), Token: rand.Text(), PID: os.Getpid()},
		path: infoPath(dataDir),
		done: make(chan struct{}),
	}
	if err := writeFile(s.path, s.info); err != nil {
		l.Close()
		return nil, err
	}
	s.http = http.Server{
		Handler:           handler(b, s.info.Addr, s.info.Token),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	go func() {
		defer close(s.done)
		if err := s.http.Serve(l); !errors.Is(err, http.ErrServerClosed) {
			log.Error("the HTTP server has stopped", "error", err)
		}
	}()
	return s, nil
}

// writeFile replaces a file that only the user may read. It never exists half
// written.
func writeFile(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".new"
	os.Remove(tmp) // may have other permissions
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// URL is the address of the search page. It gives access to the index.
func (s *Server) URL() string { return "http://" + s.info.Addr + "/#" + s.info.Token }

// Close stops the server.
func (s *Server) Close() error {
	err := os.Remove(s.path)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if s.http.Shutdown(ctx) != nil {
		s.http.Close()
	}
	<-s.done
	return err
}

// handler serves the page and the API.
func handler(b Backend, addr, token string) http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("GET /api/search", func(w http.ResponseWriter, r *http.Request) {
		opt, err := options(r)
		if err != nil {
			reply(w, http.StatusBadRequest, err)
			return
		}
		res, err := b.Search(r.Context(), r.FormValue("q"), opt)
		switch {
		case errors.Is(err, search.ErrTooLong):
			reply(w, http.StatusBadRequest, err)
		case err != nil:
			reply(w, http.StatusServiceUnavailable, err) // usually because the client went away
		default:
			reply(w, http.StatusOK, res)
		}
	})
	api.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		s, err := b.Status(r.Context())
		if err != nil {
			reply(w, http.StatusServiceUnavailable, err)
			return
		}
		reply(w, http.StatusOK, s)
	})
	files, err := fs.Sub(page, "page")
	if err != nil {
		panic(err) // the directory is part of the program
	}
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(files))
	mux.Handle("GET /api/", authorized(token, api))
	return guard(addr, mux)
}

// guard protects against web pages of other sites.
func guard(addr string, next http.Handler) http.Handler {
	_, port, _ := net.SplitHostPort(addr)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; "+
			"base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		// A site can make its own name point to 127.0.0.1 and would then count
		// as the same origin. The browser still sends that name.
		if r.Host != addr && r.Host != "localhost:"+port {
			reply(w, http.StatusForbidden, errors.New("unexpected host name"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func authorized(token string, next http.Handler) http.Handler {
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			reply(w, http.StatusUnauthorized, errors.New("missing or wrong token"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, code int, v any) {
	if err, ok := v.(error); ok {
		v = failure{err.Error()}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v) // there is nobody left to tell about an error
}

type failure struct {
	Error string `json:"error"`
}

// kinds are the values of the parameter "kind".
var kinds = map[string]search.Kind{"": search.Any, "files": search.Files, "dirs": search.Dirs}

// options reads the parameters of a search:
//
//	limit  how many hits to return: 100 by default, 0 for all
//	kind   "files" or "dirs"
//	exact  "1" to get nothing rather than similar names
func options(r *http.Request) (opt search.Options, err error) {
	if s := r.FormValue("limit"); s != "" {
		if opt.Limit, err = strconv.Atoi(s); err != nil || opt.Limit < 0 {
			return opt, fmt.Errorf("limit is not a number: %q", s)
		}
		if opt.Limit == 0 {
			opt.Limit = math.MaxInt
		}
	}
	var ok bool
	if opt.Kind, ok = kinds[r.FormValue("kind")]; !ok {
		return opt, fmt.Errorf(`kind is neither "files" nor "dirs": %q`, r.FormValue("kind"))
	}
	opt.NoFuzzy = r.FormValue("exact") == "1"
	return opt, nil
}
