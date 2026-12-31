package search

import (
	"bytes"
	"errors"
	"slices"
	"unicode"
	"unicode/utf8"

	"github.com/GuHuiX0/everything/internal/fspath"
	"github.com/GuHuiX0/everything/internal/index"
)

// maxTokens is the number of words a query may have: one bit each in a uint32.
const maxTokens = 32

// ErrTooLong is returned for queries with more than 32 words.
var ErrTooLong = errors.New("query has too many words")

// Query is a parsed search string.
//
// Words are separated by spaces and must all occur, in any order, somewhere in
// the path. Case is ignored. "Double quotes" keep spaces inside a word. A word
// with a path separator, such as src\main, matches across directory boundaries.
// An asterisk just separates words, so *.docx and rep*2024 do what one expects.
type Query struct {
	tokens []token

	// whole is the complete query if it is more than one plain word. A file
	// called "annual report.pdf" should win when that is what was typed.
	whole []byte
}

type token struct {
	text []byte // lower case; for path tokens only the part after the last separator
	mask uint64 // Signature(text): bits every name containing text must have

	// head has the components before the last separator of a path token. The
	// first only needs to be the end of a directory name, the others must match
	// a complete one. Nil for plain tokens.
	head [][]byte

	// chars are the characters of text, for fuzzy matching. Nil if the token
	// is too short for that to be meaningful, or a path token.
	chars [][]byte
}

// Parse splits a search string into tokens.
func Parse(s string) (Query, error) {
	var q Query
	var words [][]byte
	var word []byte
	quoted, inWord, plain := false, false, true
	flush := func() {
		if len(word) > 0 {
			words = append(words, word)
		}
		word, inWord = nil, false
	}
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
			plain = false
		case !quoted && (unicode.IsSpace(r) || r == '*'):
			if inWord {
				flush()
			}
			plain = plain && r != '*'
		default:
			if r == '/' {
				r = rune(fspath.Sep) // forward slashes work on Windows, too
			}
			word = index.AppendLower(word, string(r))
			inWord = true
		}
	}
	flush()
	if plain && len(words) > 1 {
		q.whole = bytes.Join(words, []byte{' '})
	}

	for _, w := range words {
		t := token{text: w}
		if parts := bytes.Split(w, []byte{fspath.Sep}); len(parts) > 1 {
			t.text = parts[len(parts)-1]
			t.head = parts[:len(parts)-1]
			// One state bit per component; a deeper path only matches its end.
			if n := len(t.head); n > 32 {
				t.head = t.head[n-32:]
			}
		} else if utf8.RuneCount(w) >= 3 {
			for rest := w; len(rest) > 0; {
				_, n := utf8.DecodeRune(rest)
				t.chars = append(t.chars, rest[:n])
				rest = rest[n:]
			}
		}
		t.mask = index.Signature(t.text)
		same := func(o token) bool {
			return bytes.Equal(o.text, t.text) && slices.EqualFunc(o.head, t.head, bytes.Equal)
		}
		if !slices.ContainsFunc(q.tokens, same) {
			q.tokens = append(q.tokens, t)
		}
	}
	if len(q.tokens) > maxTokens {
		return Query{}, ErrTooLong
	}
	// Longest first: it is the least likely to match, which decides how quickly
	// an entry can be ruled out.
	slices.SortStableFunc(q.tokens, func(a, b token) int { return len(b.text) - len(a.text) })
	return q, nil
}

// Quality of the match between one token and one entry. The gaps between the
// values are multiples of 10, see score.
const (
	qualityPath   = 10  // found in the path only
	qualityInside = 40  // in the middle of a word of the name
	qualityWord   = 50  // at the start of a word of the name
	qualityPrefix = 70  // at the start of the name
	qualityStem   = 90  // the name without its extension
	qualityExact  = 100 // the whole name
)

// quality rates text as a part of name, or returns 0 if it does not occur.
func quality(name, text []byte) int {
	i := bytes.Index(name, text)
	if i < 0 {
		return 0
	}
	if i == 0 {
		return prefixQuality(name, text)
	}
	for !startsWord(name, i) {
		next := bytes.Index(name[i+1:], text)
		if next < 0 {
			return qualityInside
		}
		i += 1 + next
	}
	return qualityWord
}

// prefixQuality rates text, which name starts with.
func prefixQuality(name, text []byte) int {
	rest := name[len(text):]
	switch {
	case len(rest) == 0:
		return qualityExact
	case rest[0] == '.' && bytes.LastIndexByte(rest, '.') == 0:
		return qualityStem
	}
	return qualityPrefix
}

func startsWord(name []byte, i int) bool {
	if i == 0 {
		return true
	}
	b := name[i-1]
	return b < utf8.RuneSelf && !('a' <= b && b <= 'z' || '0' <= b && b <= '9')
}

// fuzzyQuality rates how well the characters of a token fit a name when other
// characters are allowed in between: 0 if they do not occur in order, otherwise
// 1 to 9, higher the closer together they are.
func fuzzyQuality(name []byte, chars [][]byte) int {
	end := 0
	for _, ch := range chars {
		i := bytes.Index(name[end:], ch)
		if i < 0 {
			return 0
		}
		end += i + len(ch)
	}
	// Going back from there finds the shortest stretch with the same end.
	start, n := end, 0
	for i := len(chars) - 1; i >= 0; i-- {
		start = bytes.LastIndex(name[:start], chars[i])
		n += len(chars[i])
	}
	q := 1 + 7*n/(end-start)
	if startsWord(name, start) {
		q++
	}
	return q
}
