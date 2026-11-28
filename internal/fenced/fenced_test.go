package fenced

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCapRunes(t *testing.T) {
	// A message whose excerpt alone exceeds the cap still fits.
	if got := CapRunes(strings.Repeat("x", 500), MaxProblemLen); utf8.RuneCountInString(got) != MaxProblemLen || !strings.HasSuffix(got, "…") {
		t.Errorf("CapRunes = %d runes", utf8.RuneCountInString(got))
	}
	if got := CapRunes("short", MaxProblemLen); got != "short" {
		t.Errorf("CapRunes = %q", got)
	}
}

func TestFinder_OnlyItsInfoString(t *testing.T) {
	text := "a\n```task-spec\n{}\n```\nb\n```task-plan\n{\"x\":1}\n```\nc"
	bs := NewFinder("task-plan").Blocks(text)
	if len(bs) != 1 || strings.TrimSpace(bs[0].Body) != `{"x":1}` {
		t.Fatalf("Blocks = %+v", bs)
	}
	if got := NewFinder("task-plan").Strip(text); got != "a\n```task-spec\n{}\n```\nb\n\nc" {
		t.Errorf("Strip = %q", got)
	}
}

// streamAll feeds pieces to a StreamFilter and returns everything it lets
// through, Flush included.
func streamAll(f *StreamFilter, pieces ...string) string {
	var out string
	for _, p := range pieces {
		out += f.Write(p)
	}
	return out + f.Flush()
}

func TestStreamFilter_HidesBlocks(t *testing.T) {
	f := NewFinder("task-plan")
	block := "```task-plan\n{\"tasks\":[]}\n```\n"
	for _, tc := range []struct {
		name   string
		pieces []string
		want   string
	}{
		{"whole", []string{"Prose.\n\n" + block + "After."}, "Prose.\n\nAfter."},
		{"char by char", strings.Split("Prose.\n\n"+block+"After.", ""), "Prose.\n\nAfter."},
		{"fence split", []string{"Prose.\n``", "`task-", "plan  \n{}\n`", "``"}, "Prose.\n"},
		{"mid-line mention", []string{"Use a ", "```task-plan\n", "block."}, "Use a ```task-plan\nblock."},
		{"other info", []string{"```task-spec\n{}\n```\n"}, "```task-spec\n{}\n```\n"},
		{"longer info", []string{"```task-planner\nx\n```"}, "```task-planner\nx\n```"},
		{"unclosed kept", []string{"A\n```task-plan\n{\"tasks\""}, "A\n```task-plan\n{\"tasks\""},
		{"two blocks", []string{block, "B\n", block}, "B\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := streamAll(f.NewStreamFilter(), tc.pieces...); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// Text that can't start a fence is let through as it arrives, not held.
func TestStreamFilter_PassesProseImmediately(t *testing.T) {
	s := NewFinder("task-plan").NewStreamFilter()
	if got := s.Write("Hel"); got != "Hel" {
		t.Errorf("Write(Hel) = %q", got)
	}
	if got := s.Write("lo `"); got != "lo `" {
		t.Errorf("mid-line Write = %q", got)
	}
	if got := s.Write("\n``"); got != "\n" {
		t.Errorf("possible fence: Write = %q, want the newline only", got)
	}
	if got := s.Write("x"); got != "``x" {
		t.Errorf("not a fence after all: Write = %q", got)
	}
}

// The filter drops exactly what Blocks finds, however the text is split:
// what it lets through is the text with every block cut out, with the
// newline ending its closing fence (the filter drops whole lines).
func TestStreamFilter_MatchesBlocks(t *testing.T) {
	f := NewFinder("task-plan")
	block := "```task-plan\n{\"tasks\":[]}\n```\n"
	for _, text := range []string{
		"Prose.\n\n" + block + "After.",
		"A\n```task-plan\nprose the agent wrote instead\n" + block + "B",
		"```task-plan\n```task-plan\n" + block,
		"A\n```task-plan\nnever closed\nB",
		block + "B\n```task-plan\nC\n" + block + "D",
		"```task-plan\n{}\n```",
	} {
		want := text
		for _, b := range f.Blocks(text) {
			end := b.End
			if end < len(want) && want[end] == '\n' {
				end++
			}
			want = want[:b.Start] + want[end:]
		}
		for _, pieces := range [][]string{{text}, strings.Split(text, "")} {
			if got := streamAll(f.NewStreamFilter(), pieces...); got != want {
				t.Errorf("%q in %d pieces: got %q, want %q", text, len(pieces), got, want)
			}
		}
	}
}
