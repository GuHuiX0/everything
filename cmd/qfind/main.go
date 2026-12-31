// Command qfind finds files by a few characters of their name.
//
// One process at a time owns the index: "qfind serve", or an interactive
// session. It follows changes on the disk and answers on 127.0.0.1. All others
// ask it. If there is none they load the snapshot it left behind.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/GuHuiX0/everything/internal/config"
	"github.com/GuHuiX0/everything/internal/engine"
	"github.com/GuHuiX0/everything/internal/search"
	"github.com/GuHuiX0/everything/internal/server"
)

const usage = `qfind finds files by a few characters of their name.

  qfind WORD...          search
  qfind                  search interactively
  qfind serve            keep the index up to date and offer a search page
  qfind scan             compare the index with the disk once
  qfind status           show what is indexed
  qfind init [DIR...]    create a settings file, for these directories
  qfind version

Upper and lower case are the same. All words must occur in the path, in any
order. "Quotes" keep spaces inside a word, src\main matches across directories,
and *.docx works as expected. To search for a word like "scan", use
"qfind search scan".

`

// The .syso files contain app.manifest. The linker adds them to the program.
//
//go:generate go run ../../tools/winres

// version is set with -ldflags "-X main.version=1.2.3".
var version = "dev"

// Exit codes, the same as those of grep.
const (
	exitFound   = 0
	exitNothing = 1
	exitError   = 2
)

func main() {
	// The index contains no pointers, so a garbage collection takes less than a
	// millisecond, however large it is. But it counts as live memory, and by
	// default the heap may grow to twice that before the next collection.
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(25)
	}
	// SIGTERM is also what Go makes of the console window being closed and of
	// the user logging off. There are a few seconds left to save the index.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// If that takes too long, another Ctrl+C ends the program at once. Not right
	// away, because holding the keys down for a moment sends more than one.
	context.AfterFunc(ctx, func() { time.AfterFunc(3*time.Second, stop) })
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// app is one invocation of the program. What was asked for goes to out, and
// everything else to err.
type app struct {
	in  io.Reader
	out *printer
	err io.Writer
	log *slog.Logger
	cfg config.Config
	opt search.Options
}

func (a *app) say(format string, args ...any) { fmt.Fprintf(a.err, format+"\n", args...) }

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	a := &app{in: stdin, err: stderr, out: &printer{w: stdout, terminal: isTerminal(stdout)}}
	flags := flag.NewFlagSet("qfind", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {}
	flags.IntVar(&a.opt.Limit, "n", 25, "print at most this `number` of results, 0 for all")
	flags.BoolVar(&a.opt.NoFuzzy, "exact", false, "print nothing rather than similar names if there is no match")
	flags.BoolVar(&a.out.long, "l", false, "print date and size as well")
	flags.BoolVar(&a.out.json, "json", false, "print JSON")
	files := flags.Bool("files", false, "find only files")
	dirs := flags.Bool("dirs", false, "find only directories")
	data := flags.String("data", "", "`directory` for settings and index")
	verbose := flags.Bool("v", false, "print what is going on")
	words, err := parse(flags, args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, usage)
		flags.SetOutput(stdout)
		flags.PrintDefaults()
		return exitFound
	}
	if err != nil {
		a.say("Use qfind -h for help.")
		return exitError
	}
	if a.opt.Limit <= 0 {
		a.opt.Limit = math.MaxInt
	}
	switch {
	case *files && !*dirs:
		a.opt.Kind = search.Files
	case *dirs && !*files:
		a.opt.Kind = search.Dirs
	}
	level := slog.LevelWarn
	if *verbose {
		level = slog.LevelDebug
	}
	a.log = slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	command := "interactive"
	if len(words) > 0 {
		switch command = words[0]; command {
		case "search", "serve", "scan", "status", "init", "version":
			words = words[1:]
		default:
			command = "search"
		}
	}
	code, err := a.do(ctx, command, *data, words)
	switch {
	case ctx.Err() != nil && errors.Is(err, context.Canceled):
		a.say("Interrupted.")
	case err != nil:
		a.say("qfind: %v", err)
	default:
		return code
	}
	return exitError
}

// parse allows flags anywhere, not just before the first word. Everything after
// "--" is a word.
func parse(flags *flag.FlagSet, args []string) (words []string, err error) {
	for {
		if err := flags.Parse(args); err != nil {
			return nil, err
		}
		rest := flags.Args()
		if n := len(args) - len(rest); len(rest) == 0 || n > 0 && args[n-1] == "--" {
			return append(words, rest...), nil
		}
		words, args = append(words, rest[0]), rest[1:]
	}
}

func (a *app) do(ctx context.Context, command, dataDir string, words []string) (int, error) {
	if len(words) > 0 && command != "search" && command != "init" {
		return 0, fmt.Errorf("%s takes no arguments; to search for this, use: qfind search %[1]s %s", command, strings.Join(words, " "))
	}
	if command == "version" {
		a.out.line("qfind " + version)
		return exitFound, nil
	}
	var err error
	if dataDir == "" {
		dataDir, err = config.DefaultDataDir()
	} else {
		dataDir, err = filepath.Abs(dataDir)
	}
	if err != nil {
		return 0, err
	}
	if command == "init" {
		return exitFound, a.init(dataDir, words)
	}
	if a.cfg, err = config.Load(dataDir); err != nil {
		return 0, err
	}
	switch command {
	case "search":
		return a.search(ctx, strings.Join(words, " "))
	case "serve":
		return exitFound, a.serve(ctx)
	case "scan":
		return exitFound, a.scan(ctx)
	case "status":
		return exitFound, a.status(ctx)
	}
	return exitFound, a.interactive(ctx)
}

func (a *app) init(dataDir string, dirs []string) error {
	path, err := config.Create(dataDir, dirs)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("there are settings already, edit or delete them: %s", path)
	}
	if err != nil {
		return err
	}
	a.say("Edit this file to choose what is indexed and what is ignored:")
	a.out.line(path)
	return nil
}

// search answers a single query.
func (a *app) search(ctx context.Context, query string) (int, error) {
	res, saved, err := a.find(ctx, query)
	if err != nil {
		return 0, err
	}
	a.out.result(res)
	if !a.out.json { // which contains all of this
		if res.Total == 0 {
			a.say("Nothing found.")
		}
		if res.Fuzzy {
			a.say("Nothing contains exactly that. These names are similar.")
		}
		if more := res.Total - len(res.Hits); more > 0 {
			a.say("%s more, use -n 0 to see all of them.", count(more, "result"))
		}
	}
	// What was not found may just be newer than the index.
	if !saved.IsZero() && (res.Total == 0 || res.Fuzzy || time.Since(saved) > 10*time.Minute) {
		a.say("The index is from %s. \"qfind scan\" updates it, \"qfind serve\" keeps it up to date.", saved.Local().Format(timeFormat))
	}
	if res.Total == 0 {
		return exitNothing, nil
	}
	return exitFound, nil
}

// find asks the process that keeps the index up to date. If there is none, it
// looks into the saved index and also returns how old that is.
func (a *app) find(ctx context.Context, query string) (res search.Result, saved time.Time, err error) {
	c := a.connect(ctx)
	if c != nil {
		if s, err := c.Status(ctx); err == nil && s.Current.IsZero() {
			a.say("The first scan is still running. Results are incomplete.")
		}
		res, err = c.Search(ctx, query, a.opt)
		return res, saved, err
	}
	x, saved, err := engine.Snapshot(ctx, a.cfg)
	if err != nil {
		a.log.Warn("cannot use the snapshot", "error", err)
		saved = time.Time{}
	}
	if saved.IsZero() {
		e, err := a.scanned(ctx)
		if err == nil {
			defer a.close(e)
			res, err = e.Search(ctx, query, a.opt)
			return res, saved, err
		}
		if !errors.Is(err, engine.ErrInUse) || x == nil {
			return res, saved, err
		}
		a.say("Another qfind is still building the index. Results are incomplete.")
	}
	res, err = engine.Search(ctx, x, query, a.opt)
	return res, saved, err
}

// connect returns a client for the process that owns the index, or nil if there
// is none that can be reached.
func (a *app) connect(ctx context.Context) *server.Client {
	if !engine.Running(a.cfg.DataDir) {
		return nil
	}
	c, err := server.Dial(ctx, a.cfg.DataDir)
	if err != nil {
		a.log.Debug("cannot reach the running instance", "error", err)
		return nil
	}
	return c
}

// scan brings the index up to date once.
func (a *app) scan(ctx context.Context) error {
	e, err := a.scanned(ctx)
	if err != nil {
		return err
	}
	if err := e.Close(); err != nil {
		return err
	}
	s, _ := e.Status(ctx)
	a.out.status(s, a.cfg.DataDir, "")
	return nil
}

// scanned starts an engine without a watcher and waits for the first scan.
func (a *app) scanned(ctx context.Context) (*engine.Engine, error) {
	cfg := a.cfg
	cfg.Watch = "off"
	e, err := engine.Start(cfg, a.log)
	if err != nil {
		return nil, err
	}
	progress := time.NewTicker(time.Second)
	defer progress.Stop()
	for shown := false; ; {
		select {
		case <-progress.C:
			if isTerminal(a.err) {
				s, _ := e.Status(ctx)
				fmt.Fprintf(a.err, "\rScanning, %s so far ", count(s.Files, "file"))
				shown = true
			}
			continue
		case <-e.Ready():
		case <-ctx.Done():
		}
		if shown {
			a.say("")
		}
		if err := ctx.Err(); err != nil {
			a.close(e)
			return nil, err
		}
		return e, nil
	}
}

func (a *app) close(e *engine.Engine) {
	if err := e.Close(); err != nil {
		a.log.Error("cannot save the index", "error", err)
	}
}

func (a *app) status(ctx context.Context) error {
	if c := a.connect(ctx); c != nil {
		s, err := c.Status(ctx)
		if err == nil {
			a.out.status(s, a.cfg.DataDir, c.URL())
		}
		return err
	}
	x, when, err := engine.Snapshot(ctx, a.cfg)
	if err != nil {
		return err
	}
	stats := x.Stats()
	s := engine.Status{Files: stats.Files, Dirs: stats.Dirs, IndexBytes: stats.Bytes, Current: when, Roots: []engine.RootStatus{}}
	for _, path := range a.cfg.Roots {
		s.Roots = append(s.Roots, engine.RootStatus{Path: path})
	}
	a.out.status(s, a.cfg.DataDir, "")
	return nil
}

// session is access to an index that is kept up to date.
type session struct {
	server.Backend
	own   bool   // by this process
	page  string // address of the search page, empty if there is none
	close func()
}

// open connects to the process that owns the index, or becomes that process.
func (a *app) open(ctx context.Context) (session, error) {
	if c := a.connect(ctx); c != nil {
		return session{Backend: c, page: c.URL(), close: func() {}}, nil
	}
	e, err := engine.Start(a.cfg, a.log)
	if errors.Is(err, engine.ErrInUse) {
		return session{}, fmt.Errorf("%w, but it cannot be reached", err)
	}
	if err != nil {
		return session{}, err
	}
	s := session{Backend: e, own: true, close: func() { a.close(e) }}
	if a.cfg.Listen != "" {
		srv, err := server.Start(a.cfg.Listen, a.cfg.DataDir, e, a.log)
		if err != nil {
			a.close(e)
			return session{}, err
		}
		s.page = srv.URL()
		s.close = func() {
			if err := srv.Close(); err != nil {
				a.log.Warn("stopping the server", "error", err)
			}
			a.close(e)
		}
	}
	go func() {
		// The first scan leaves a lot of garbage behind.
		select {
		case <-e.Ready():
			debug.FreeOSMemory()
		case <-ctx.Done():
		}
	}()
	return s, nil
}

// greet says how much can be found right after the start.
func (a *app) greet(st engine.Status, more string) {
	if st.Current.IsZero() {
		a.say("The index is being built for the first time. Until then, results are incomplete.")
	} else {
		a.say("%s in the index%s.", count(st.Files, "file"), more)
	}
}

func (a *app) serve(ctx context.Context) error {
	s, err := a.open(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	st, err := s.Status(ctx)
	if err != nil {
		return err
	}
	if s.own {
		a.greet(st, ", comparing it with the disk now")
	} else {
		a.say("qfind is running already.")
	}
	if s.page != "" {
		a.say("Search page, only for you:")
		a.out.line(s.page)
	}
	if s.own {
		a.say("Press Ctrl+C to stop.")
		<-ctx.Done()
	}
	return nil
}
