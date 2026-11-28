// Package fenced finds the fenced JSON blocks an interactive agent writes
// into its messages (```task-spec```, ```task-plan```), describes why one
// can't be read, and strips them from the chat text. internal/spec and
// internal/plan share it, so both blocks are found and reported alike.
package fenced

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"unicode/utf8"
)

// fence is the Markdown code-fence delimiter. Defined as a const so the
// regexes below can be interpreted string literals (Go raw strings can't
// contain backticks).
const fence = "```"

// closeRe matches a closing ``` fence on a line of its own. Like the
// opening fence (Finder), it is anchored to the start of a line: a fence
// marker mentioned mid-sentence (the agent describing the block format in
// prose) must not open a block, or it swallows everything up to the real
// block's opening fence and the block is lost — seen in production
// 2026-09-18.
var closeRe = regexp.MustCompile("(?m)^" + fence + `[ \t]*$`)

// Finder finds the blocks of one info string (the word after the opening
// fence, e.g. "task-spec").
type Finder struct {
	info   string
	openRe *regexp.Regexp
}

// NewFinder returns a Finder for ```<info> blocks. info is matched literally.
func NewFinder(info string) *Finder {
	return &Finder{info: info, openRe: regexp.MustCompile("(?m)^" + fence + regexp.QuoteMeta(info) + `[ \t]*$`)}
}

// Block is one fenced block: [Start, End) covers both fences; Body is the
// text between them.
type Block struct {
	Start, End int
	Body       string
}

// Blocks returns every well-formed block in text, newest first. Openings
// are paired with the nearest closing fence that follows them, scanning
// from the last opening backwards so that an earlier unclosed opening (a
// prose mention at line start, or a block the agent never closed) can
// neither claim the newest block's closing fence nor mask the block
// itself. An opening with no closing fence after it is not a block.
func (f *Finder) Blocks(text string) []Block {
	opens := f.openRe.FindAllStringIndex(text, -1)
	var out []Block
	limit := len(text) // blocks must end before the previously found one starts
	for i := len(opens) - 1; i >= 0; i-- {
		o := opens[i]
		if o[1] >= limit {
			continue // this opening sits inside a block already claimed
		}
		rest := text[o[1]:limit]
		c := closeRe.FindStringIndex(rest)
		if c == nil {
			continue
		}
		out = append(out, Block{
			Start: o[0],
			End:   o[1] + c[1],
			Body:  rest[:c[0]],
		})
		limit = o[0]
	}
	return out
}

// LastStart returns the offset in text where the newest block starts, or
// -1 when text has none.
func (f *Finder) LastStart(text string) int {
	if bs := f.Blocks(text); len(bs) > 0 {
		return bs[0].Start
	}
	return -1
}

// StreamFilter hides the Finder's blocks from text that arrives in pieces
// (an agent's streamed deltas), so a block never reaches the chat while it
// streams. Lines are judged as Blocks judges them: an opening fence on a
// line of its own starts hiding, a closing fence on a line of its own ends
// it, and the block — both fences included — is dropped. A second opening
// before the first one closed shows the first and what followed it (Blocks
// doesn't pair it either) and starts hiding again. A line that might
// still become an opening fence is held until it is complete. Not safe for
// concurrent use.
type StreamFilter struct {
	f *Finder
	// line is the current line's text not yet emitted or dropped.
	line string
	// midLine: part of the current line was already emitted, so the line
	// can no longer be an opening fence.
	midLine bool
	// inBlock: an opening fence was seen and no closing fence yet; held is
	// the block so far, returned by Flush if it never closes.
	inBlock bool
	held    string
}

// NewStreamFilter returns a StreamFilter for the Finder's blocks.
func (f *Finder) NewStreamFilter() *StreamFilter {
	return &StreamFilter{f: f}
}

// Write takes the next piece of text and returns the part of it (and of
// earlier held text) that can be shown now.
func (s *StreamFilter) Write(piece string) string {
	var out strings.Builder
	s.line += piece
	for {
		i := strings.IndexByte(s.line, '\n')
		if i < 0 {
			break
		}
		line := s.line[:i]
		s.line = s.line[i+1:]
		switch {
		case s.inBlock && s.f.openRe.MatchString(line):
			// A new opening before the held one closed: as Blocks pairs
			// them, the held opening isn't a block, so it and the text
			// after it are shown, and the block starts here.
			out.WriteString(s.held)
			s.held = line + "\n"
		case s.inBlock:
			s.held += line + "\n"
			if closeRe.MatchString(line) {
				s.inBlock, s.held = false, ""
			}
		case !s.midLine && s.f.openRe.MatchString(line):
			s.inBlock, s.held = true, line+"\n"
		default:
			out.WriteString(line + "\n")
		}
		s.midLine = false
	}
	if !s.inBlock && s.line != "" && (s.midLine || !s.mayOpen(s.line)) {
		out.WriteString(s.line)
		s.line, s.midLine = "", true
	}
	return out.String()
}

// Flush returns the text still held — an unfinished line, or a block that
// never closed (Blocks wouldn't strip it either) — and resets the filter
// for the next message. A block whose closing fence ends the text, with no
// newline after it, is closed and stays hidden.
func (s *StreamFilter) Flush() string {
	rest := s.held + s.line
	if s.inBlock && closeRe.MatchString(s.line) {
		rest = ""
	}
	*s = StreamFilter{f: s.f}
	return rest
}

// mayOpen reports whether partial, the start of a line, could still turn
// out to be an opening fence once the line is complete.
func (s *StreamFilter) mayOpen(partial string) bool {
	open := fence + s.f.info
	if len(partial) <= len(open) {
		return strings.HasPrefix(open, partial)
	}
	return strings.HasPrefix(partial, open) && strings.Trim(partial[len(open):], " \t") == ""
}

// Strip removes all of the Finder's blocks from text and trims surrounding
// whitespace, leaving the user-facing prose.
func (f *Finder) Strip(text string) string {
	// Blocks is newest-first, so removing in order keeps earlier offsets valid.
	for _, b := range f.Blocks(text) {
		text = text[:b.Start] + text[b.End:]
	}
	return strings.TrimSpace(text)
}

const (
	// MaxProblemLen caps a whole problem string, in characters. It is
	// quoted back to the agent and may be shown to the user.
	MaxProblemLen = 300
	// excerptRadius is how many characters of the block are shown on each
	// side of the error position.
	excerptRadius = 30
)

// DescribeProblem turns an unmarshal error on a block's body into a
// one-line problem: the error, its line and column, and an excerpt around
// it. Line and column are 1-based and count from the first line of JSON
// inside the block (the line after the opening fence). The problem is
// built only from fixed wording and the block's own text, and capped at
// MaxProblemLen characters.
func DescribeProblem(body string, err error) string {
	// The body starts with the newline that ends the opening fence's line;
	// drop it so line 1 is the block's first content line.
	body = strings.TrimPrefix(body, "\n")
	lead := len(body) - len(strings.TrimLeft(body, " \t\r\n"))
	raw := strings.TrimSpace(body)

	var (
		msg    string
		offset int64
	)
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syn):
		msg = syn.Error()
		offset = syn.Offset - 1 // Offset is just past the offending byte
	case errors.As(err, &typ):
		msg = fmt.Sprintf("%q is %s, want %s", typ.Field, article(typ.Value), describeType(typ.Type))
		offset = typ.Offset - 1 // Offset is just past the offending value
	default:
		msg = "invalid JSON"
	}
	if offset < 0 {
		offset = 0
	}
	if offset > int64(len(raw)) {
		offset = int64(len(raw))
	}
	pos := lead + int(offset)

	before := body[:pos]
	line := strings.Count(before, "\n") + 1
	col := utf8.RuneCountInString(before[strings.LastIndex(before, "\n")+1:]) + 1

	out := fmt.Sprintf("%s at line %d, column %d", msg, line, col)
	if ex := excerpt(raw, int(offset)); ex != "" {
		out += ", near: " + ex
	}
	return CapRunes(out, MaxProblemLen)
}

// excerpt returns about 2*excerptRadius characters of raw centred on byte
// offset pos, on one line, with "…" marking a cut at either end.
func excerpt(raw string, pos int) string {
	rs := []rune(raw)
	at := utf8.RuneCountInString(raw[:pos])
	start, end := max(at-excerptRadius, 0), min(at+excerptRadius, len(rs))
	ex := strings.Join(strings.Fields(string(rs[start:end])), " ")
	if ex == "" {
		return ""
	}
	if start > 0 {
		ex = "…" + ex
	}
	if end < len(rs) {
		ex += "…"
	}
	return ex
}

// article prefixes a JSON value kind as encoding/json names it ("string",
// "number", "array", "object", "bool") with "a" / "an".
func article(kind string) string {
	switch kind {
	case "array", "object":
		return "an " + kind
	case "bool":
		return "a boolean"
	}
	return "a " + kind
}

// describeType names the JSON shape a Go field expects.
func describeType(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Slice:
		return "an array of " + describeType(t.Elem()) + "s"
	case reflect.String:
		return "string"
	case reflect.Struct:
		return "object"
	}
	return t.String()
}

// CapRunes truncates s to at most n characters, ending in "…" when cut.
func CapRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
