// Package spec extracts the structured task-spec an interactive agent
// maintains across a conversation. The agent is instructed (via its
// appended system prompt) to keep a fenced ```task-spec``` block of JSON
// at the end of its messages; this package finds the latest valid block
// and parses it into an agent.SpecSnapshot.
//
// Agent-agnostic: the block convention is part of how we prompt any chat
// agent, not specific to Claude Code, so this lives outside the agent
// packages.
package spec

import (
	"encoding/json"
	"strings"

	"github.com/deployment-io/agentbox/internal/agent"
	"github.com/deployment-io/agentbox/internal/fenced"
)

// blocks finds ```task-spec``` blocks: an opening fence on a line of its
// own, paired with the nearest closing fence after it, newest first (see
// fenced.Finder.Blocks).
var blocks = fenced.NewFinder("task-spec")

// parsedSpec mirrors the JSON the agent emits inside the block. Field
// names track the system-prompt schema.
type parsedSpec struct {
	Title       string   `json:"title"`
	Goal        string   `json:"goal"`
	Context     string   `json:"context"`
	Acceptance  []string `json:"acceptance_criteria"`
	Assumptions []string `json:"assumptions"`
	OutOfScope  []string `json:"out_of_scope"`
	Readiness   string   `json:"readiness"`
	Notes       string   `json:"readiness_notes"`
	Complexity  string   `json:"complexity"`
}

// Extract returns the task-spec parsed from the latest valid
// ```task-spec``` block in text, and ok=true. It returns ok=false when no
// block is present, when no block parses as JSON, or when the latest
// parseable block carries no substance (no title and no goal). Blocks are
// scanned newest-first, so the most recent valid spec wins and an older
// one is used only as a fallback when newer blocks are malformed.
func Extract(text string) (agent.SpecSnapshot, bool) {
	s, ok, _ := Inspect(text)
	return s, ok
}

// Inspect returns what Extract returns plus a problem: a one-line
// description of why the NEWEST ```task-spec``` block in text can't be
// read (invalid JSON, or a field of the wrong type), naming the error, its
// line and column within the block, and an excerpt around it. problem is
// empty when the newest block parses, when it parses but is content-free
// (skipped, as in Extract), and when text has no block at all. A newer
// broken block after an older valid one yields both the older spec and a
// problem: the spec the agent meant to send is the broken one.
//
// The problem is built only from fixed wording and the block's own text,
// and capped at maxProblemLen characters.
func Inspect(text string) (spec agent.SpecSnapshot, ok bool, problem string) {
	for i, b := range blocks.Blocks(text) {
		raw := strings.TrimSpace(b.Body)
		var p parsedSpec
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			if i == 0 {
				problem = fenced.DescribeProblem(b.Body, err)
			}
			continue
		}
		// A content-free block ({} or whitespace) isn't a spec — keep
		// looking so it doesn't mask an earlier substantive one and so
		// the dashboard's "no spec yet" state stays accurate.
		if p.Title == "" && p.Goal == "" {
			continue
		}
		return agent.SpecSnapshot{
			Title:       p.Title,
			Goal:        p.Goal,
			Context:     p.Context,
			Acceptance:  p.Acceptance,
			Assumptions: p.Assumptions,
			OutOfScope:  p.OutOfScope,
			Readiness:   p.Readiness,
			Notes:       p.Notes,
			Complexity:  p.Complexity,
			Raw:         raw,
		}, true, problem
	}
	return agent.SpecSnapshot{}, false, problem
}

// maxProblemLen caps the whole problem string, in characters.
const maxProblemLen = fenced.MaxProblemLen

// LastStart returns the offset in text where the newest ```task-spec```
// block starts, or -1 when there is none.
func LastStart(text string) int {
	return blocks.LastStart(text)
}

// Strip removes all ```task-spec``` blocks from text and trims surrounding
// whitespace, leaving the user-facing prose. Used to keep the machine-only
// spec block out of the rendered chat message.
func Strip(text string) string {
	return blocks.Strip(text)
}
