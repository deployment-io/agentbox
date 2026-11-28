// Package plan extracts the plan of Tasks an interactive agent writes when
// one outcome needs several dependent Tasks: a fenced ```task-plan``` block
// of JSON, found exactly as internal/spec finds ```task-spec``` blocks
// (internal/fenced), parsed into an agent.PlanSnapshot and checked against
// the rules deployment-server applies to a plan (deployment-runner-kit
// session_models.ValidatePlan), all but the one that needs the session.
//
// Agent-agnostic for the same reason as internal/spec.
package plan

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/deployment-io/agentbox/internal/agent"
	"github.com/deployment-io/agentbox/internal/fenced"
)

// blocks finds ```task-plan``` blocks, newest first.
var blocks = fenced.NewFinder("task-plan")

// Limits of ValidatePlan.
const (
	maxKeyRunes    = 40
	maxTitleBytes  = 200
	maxReasonRunes = 200
	whenMerge      = "merge"
)

// parsedPlan mirrors the JSON the agent emits inside the block.
type parsedPlan struct {
	Tasks []parsedTask `json:"tasks"`
	Edges []parsedEdge `json:"edges"`
}

type parsedTask struct {
	Key          string   `json:"key"`
	Title        string   `json:"title"`
	Goal         string   `json:"goal"`
	Context      string   `json:"context"`
	Acceptance   []string `json:"acceptance_criteria"`
	Assumptions  []string `json:"assumptions"`
	OutOfScope   []string `json:"out_of_scope"`
	Complexity   string   `json:"complexity"`
	Readiness    string   `json:"readiness"`
	Notes        string   `json:"readiness_notes"`
	Repositories []string `json:"repositories"`
}

type parsedEdge struct {
	From   string `json:"from"`
	To     string `json:"to"`
	When   string `json:"when"`
	Reason string `json:"reason"`
}

// Inspect returns the plan parsed from the newest ```task-plan``` block in
// text that is readable — valid JSON of the right types that breaks none of
// the plan's rules — and ok=true; ok=false when there is none. problem is a
// one-line description of why the NEWEST block can't be read (invalid JSON
// or a wrong type, described as internal/spec describes it, or the first
// rule it breaks), capped at fenced.MaxProblemLen characters; empty when
// the newest block is readable or text has no block. As in spec.Inspect, a
// newer unreadable block after an older readable one yields both.
//
// maxTasks caps the number of Tasks; 0 skips that check.
func Inspect(text string, maxTasks int) (plan agent.PlanSnapshot, ok bool, problem string) {
	for i, b := range blocks.Blocks(text) {
		var p parsedPlan
		if err := json.Unmarshal([]byte(strings.TrimSpace(b.Body)), &p); err != nil {
			if i == 0 {
				problem = fenced.DescribeProblem(b.Body, err)
			}
			continue
		}
		if broken := validate(p, maxTasks); broken != "" {
			if i == 0 {
				// Keys and names are quoted as written and may hold
				// newlines; the problem stays on one line.
				problem = fenced.CapRunes(strings.Join(strings.Fields(broken), " "), fenced.MaxProblemLen)
			}
			continue
		}
		return snapshot(p), true, problem
	}
	return agent.PlanSnapshot{}, false, problem
}

// LastStart returns the offset in text where the newest ```task-plan```
// block starts, or -1 when there is none.
func LastStart(text string) int {
	return blocks.LastStart(text)
}

// NewStreamFilter returns a filter that hides ```task-plan``` blocks from
// streamed text as it arrives (fenced.StreamFilter).
func NewStreamFilter() *fenced.StreamFilter {
	return blocks.NewStreamFilter()
}

// Strip removes all ```task-plan``` blocks from text and trims surrounding
// whitespace, leaving the user-facing prose.
func Strip(text string) string {
	return blocks.Strip(text)
}

func snapshot(p parsedPlan) agent.PlanSnapshot {
	tasks := make([]agent.PlanTask, 0, len(p.Tasks))
	for _, t := range p.Tasks {
		tasks = append(tasks, agent.PlanTask{
			Key:          t.Key,
			Title:        t.Title,
			Goal:         t.Goal,
			Context:      t.Context,
			Acceptance:   t.Acceptance,
			Assumptions:  t.Assumptions,
			OutOfScope:   t.OutOfScope,
			Complexity:   t.Complexity,
			Readiness:    t.Readiness,
			Notes:        t.Notes,
			Repositories: t.Repositories,
		})
	}
	edges := make([]agent.PlanEdge, 0, len(p.Edges))
	for _, e := range p.Edges {
		edges = append(edges, agent.PlanEdge{From: e.From, To: e.To, When: e.When, Reason: e.Reason})
	}
	return agent.PlanSnapshot{Tasks: tasks, Edges: edges}
}

// validate returns the first rule p breaks, worded as ValidatePlan words
// it, or "" when it breaks none. The rule only deployment-server can check
// (a repository not among the session's) is left to it.
func validate(p parsedPlan, maxTasks int) string {
	switch n := len(p.Tasks); {
	case n == 0:
		return "the plan has no Tasks"
	case n < 2:
		return "a plan needs at least 2 Tasks; write a task-spec for one"
	case maxTasks > 0 && n > maxTasks:
		return fmt.Sprintf("the plan has %d Tasks; at most %d", n, maxTasks)
	}
	keys := make(map[string]bool, len(p.Tasks))
	for i, t := range p.Tasks {
		if broken := validateTask(i, t, keys); broken != "" {
			return broken
		}
	}
	next := make(map[string][]string, len(p.Tasks))
	for _, e := range p.Edges {
		if broken := validateEdge(e, keys, next); broken != "" {
			return broken
		}
		next[e.From] = append(next[e.From], e.To)
	}
	if c := cycle(p.Tasks, next); c != nil {
		return "the edges form a cycle: " + strings.Join(c, " → ")
	}
	return ""
}

// validateTask checks the i-th (0-based) Task and adds its key to keys.
// Keys are compared and measured as written, untrimmed, as ValidatePlan
// does: deployment-server stores them so and matches edges against them.
func validateTask(i int, t parsedTask, keys map[string]bool) string {
	key := t.Key
	switch {
	case strings.TrimSpace(key) == "":
		return fmt.Sprintf("Task %d: key is empty", i+1)
	case utf8.RuneCountInString(key) > maxKeyRunes:
		return fmt.Sprintf("Task %d: key is longer than %d characters", i+1, maxKeyRunes)
	case keys[key]:
		return fmt.Sprintf("Task %s: key is used twice", key)
	}
	keys[key] = true
	title := strings.TrimSpace(t.Title)
	switch {
	case title == "":
		return fmt.Sprintf("Task %s: title is empty", key)
	case len(title) > maxTitleBytes:
		return fmt.Sprintf("Task %s: title is longer than %d characters", key, maxTitleBytes)
	case len(t.Repositories) == 0:
		return fmt.Sprintf("Task %s: no repositories", key)
	}
	seen := make(map[string]bool, len(t.Repositories))
	for _, r := range t.Repositories {
		folded := strings.ToLower(r)
		if seen[folded] {
			return fmt.Sprintf("Task %s: %s is listed twice", key, r)
		}
		seen[folded] = true
	}
	return ""
}

// validateEdge checks e against the plan's keys and the edges before it
// (next, from → tos).
func validateEdge(e parsedEdge, keys map[string]bool, next map[string][]string) string {
	from, to := e.From, e.To
	name := fmt.Sprintf("edge %s → %s", from, to)
	switch {
	case !keys[from]:
		return fmt.Sprintf("%s: %s is not a Task of the plan", name, from)
	case !keys[to]:
		return fmt.Sprintf("%s: %s is not a Task of the plan", name, to)
	case from == to:
		return name + ": a Task can't wait for itself"
	case e.When != whenMerge:
		return fmt.Sprintf("%s: when must be %q", name, whenMerge)
	case strings.TrimSpace(e.Reason) == "":
		return name + ": reason is empty"
	case utf8.RuneCountInString(e.Reason) > maxReasonRunes:
		return fmt.Sprintf("%s: reason is longer than %d characters", name, maxReasonRunes)
	}
	for _, n := range next[from] {
		if n == to {
			return name + ": listed twice"
		}
	}
	return ""
}

// cycle returns a cycle of the edges, written from the Task reached twice
// back to it (k1 → … → k1), or nil when there is none. It searches depth
// first from each Task in plan order, following edges in edge order.
func cycle(tasks []parsedTask, next map[string][]string) []string {
	const (
		unseen = iota
		onPath
		done
	)
	state := make(map[string]int, len(tasks))
	var path []string
	var visit func(k string) []string
	visit = func(k string) []string {
		state[k] = onPath
		path = append(path, k)
		for _, n := range next[k] {
			switch state[n] {
			case onPath:
				for i, p := range path {
					if p == n {
						return append(append([]string{}, path[i:]...), n)
					}
				}
			case unseen:
				if c := visit(n); c != nil {
					return c
				}
			}
		}
		path = path[:len(path)-1]
		state[k] = done
		return nil
	}
	for _, t := range tasks {
		if k := t.Key; state[k] == unseen {
			if c := visit(k); c != nil {
				return c
			}
		}
	}
	return nil
}
