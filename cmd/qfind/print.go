package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/GuHuiX0/everything/internal/engine"
	"github.com/GuHuiX0/everything/internal/fspath"
	"github.com/GuHuiX0/everything/internal/search"
)

const timeFormat = "2006-01-02 15:04"

// printer writes results, either for people or for programs.
type printer struct {
	w          io.Writer
	terminal   bool
	long, json bool
}

func isTerminal(w any) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// line prints one line. File names can contain characters that a terminal takes
// for commands; those are not passed on to it.
func (p *printer) line(s string) {
	if p.terminal {
		s = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return unicode.ReplacementChar
			}
			return r
		}, s)
	}
	fmt.Fprintln(p.w, s)
}

func (p *printer) encode(v any) {
	e := json.NewEncoder(p.w)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	e.Encode(v)
}

func (p *printer) result(res search.Result) {
	if p.json {
		p.encode(res)
		return
	}
	for _, h := range res.Hits {
		path, size := h.Path, fileSize(h.Size)
		if h.IsDir {
			size = "folder"
			if !strings.HasSuffix(path, string(fspath.Sep)) {
				path += string(fspath.Sep)
			}
		}
		if p.long {
			path = fmt.Sprintf("%s  %8s  %s", h.MTime.Local().Format(timeFormat), size, path)
		}
		p.line(path)
	}
}

func (p *printer) status(s engine.Status, dataDir, page string) {
	if p.json {
		p.encode(s)
		return
	}
	row := func(name, format string, args ...any) {
		p.line(fmt.Sprintf("%-9s ", name) + fmt.Sprintf(format, args...))
	}
	row("index", "%s in %s, %s", count(s.Files, "file"), count(s.Dirs, "folder"), fileSize(int64(s.IndexBytes)))
	for _, r := range s.Roots {
		var notes []string
		note := func(show bool, format string, args ...any) {
			if show {
				notes = append(notes, fmt.Sprintf(format, args...))
			}
		}
		if s.Watch != "" { // an engine is running
			note(!r.Online, "not available")
			note(r.Scanning, "being scanned")
			note(!r.Scanned.IsZero(), "scanned %s in %s", r.Scanned.Local().Format(timeFormat), r.Took.Round(time.Millisecond))
			note(r.Online && !r.Watched, "changes are not followed")
			note(r.Unwatched > 0, "%s not watched", count(r.Unwatched, "folder"))
			note(r.Unreadable > 0, "%s not readable", count(r.Unreadable, "folder"))
		}
		row("root", "%s", strings.Join(append([]string{r.Path}, notes...), ", "))
	}
	switch s.Watch {
	case "":
		row("watcher", "not running")
	case "off":
		row("watcher", "off")
	default:
		row("watcher", "%s, %s", s.Watch, count(s.Watched, "watch"))
	}
	current := "not known, the first scan is not finished"
	if !s.Current.IsZero() {
		current = s.Current.Local().Format(timeFormat)
	}
	row("as of", "%s", current)
	if s.SaveError != "" {
		row("problem", "cannot save the index: %s", s.SaveError)
	}
	row("data", "%s", dataDir)
	if page != "" {
		row("page", "%s", page)
	}
}

// count returns a number with a noun: "1 file", "12,345 files".
func count(n int, noun string) string {
	digits := strconv.Itoa(n)
	var b strings.Builder
	for i, d := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(d)
	}
	b.WriteString(" " + noun)
	switch {
	case n == 1:
	case strings.HasSuffix(noun, "ch"):
		b.WriteString("es")
	default:
		b.WriteString("s")
	}
	return b.String()
}

// fileSize returns a size such as "1.5 MB".
func fileSize(n int64) string {
	const units = "KMGTPE"
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	f, i := float64(n)/1024, 0
	for ; f >= 999.5 && i < len(units)-1; i++ {
		f /= 1024
	}
	if f < 9.95 {
		return fmt.Sprintf("%.1f %cB", f, units[i])
	}
	return fmt.Sprintf("%.0f %cB", f, units[i])
}
