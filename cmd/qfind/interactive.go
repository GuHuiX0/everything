package main

import (
	"bufio"
	"context"
	"fmt"
	"strings"
)

const help = `Type a few characters of the name, or several words. Commands:
  :status   show what is indexed
  :page     show the address of the search page
  :quit     quit, as does Ctrl+C`

// interactive answers queries line by line.
func (a *app) interactive(ctx context.Context) error {
	s, err := a.open(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	st, err := s.Status(ctx)
	if err != nil {
		return err
	}
	a.greet(st, "")
	a.say("Type something to search, or :help.")

	lines := make(chan string)
	go func() { // cannot be interrupted while it waits for input
		defer close(lines)
		for in := bufio.NewScanner(a.in); in.Scan(); {
			select {
			case lines <- strings.TrimSpace(in.Text()):
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		fmt.Fprint(a.err, "> ")
		var line string
		var ok bool
		select {
		case line, ok = <-lines:
		case <-ctx.Done():
		}
		if !ok {
			a.say("")
			return nil
		}
		switch line {
		case "":
		case ":quit", ":q":
			return nil
		case ":help":
			a.say(help)
		case ":page":
			if s.page == "" {
				a.say("There is none, \"listen\" is empty in the settings.")
			} else {
				a.out.line(s.page)
			}
		case ":status":
			if st, err := s.Status(ctx); err != nil {
				a.say("qfind: %v", err)
			} else {
				a.out.status(st, a.cfg.DataDir, s.page)
			}
		default:
			if strings.HasPrefix(line, ":") {
				a.say("There is no such command, try :help.")
			} else {
				a.answer(ctx, s, line)
			}
		}
	}
}

func (a *app) answer(ctx context.Context, s session, query string) {
	res, err := s.Search(ctx, query, a.opt)
	if err != nil {
		a.say("qfind: %v", err)
		return
	}
	a.out.result(res)
	note := ""
	if res.Total > len(res.Hits) {
		note = fmt.Sprintf(", the best %d are shown", len(res.Hits))
	}
	if res.Fuzzy {
		note += ", none contains exactly that"
	}
	if st, err := s.Status(ctx); err == nil && st.Current.IsZero() {
		note += ", but the first scan is still running"
	}
	a.say("%s in %.1f ms%s", count(res.Total, "result"), float64(res.Took.Microseconds())/1000, note)
}
