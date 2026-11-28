package plan

import (
	"strings"
	"testing"
)

func block(json string) string {
	return "```task-plan\n" + json + "\n```"
}

const validPlan = `{
  "tasks": [
    {"key": "api", "title": "Add the endpoint", "goal": "G1", "context": "C1",
     "acceptance_criteria": ["a1"], "assumptions": ["s1"], "out_of_scope": ["o1"],
     "complexity": "medium", "readiness": "ready", "readiness_notes": "n1",
     "repositories": ["acme/api"]},
    {"key": "web", "title": "Call the endpoint", "repositories": ["acme/web", "acme/shared"]}
  ],
  "edges": [{"from": "api", "to": "web", "when": "merge", "reason": "web calls the new endpoint"}]
}`

func TestInspect_ValidPlan(t *testing.T) {
	p, ok, problem := Inspect("Here is the plan.\n\n"+block(validPlan), 5)
	if !ok || problem != "" {
		t.Fatalf("ok = %v, problem = %q", ok, problem)
	}
	if len(p.Tasks) != 2 || len(p.Edges) != 1 {
		t.Fatalf("plan = %+v", p)
	}
	a := p.Tasks[0]
	if a.Key != "api" || a.Title != "Add the endpoint" || a.Goal != "G1" || a.Context != "C1" ||
		a.Acceptance[0] != "a1" || a.Assumptions[0] != "s1" || a.OutOfScope[0] != "o1" ||
		a.Complexity != "medium" || a.Readiness != "ready" || a.Notes != "n1" || a.Repositories[0] != "acme/api" {
		t.Errorf("task 1 = %+v", a)
	}
	if e := p.Edges[0]; e.From != "api" || e.To != "web" || e.When != "merge" || e.Reason != "web calls the new endpoint" {
		t.Errorf("edge = %+v", e)
	}
}

func TestInspect_NewestOfTwo(t *testing.T) {
	newer := strings.Replace(validPlan, "Add the endpoint", "Newer title", 1)
	p, ok, _ := Inspect(block(validPlan)+"\n\nrevised:\n\n"+block(newer), 0)
	if !ok || p.Tasks[0].Title != "Newer title" {
		t.Errorf("ok = %v, plan = %+v, want the newer", ok, p)
	}
}

func TestInspect_MidLineMentionDoesNotOpen(t *testing.T) {
	text := "I'll write a ```task-plan block below.\n\n" + block(validPlan)
	p, ok, problem := Inspect(text, 0)
	if !ok || problem != "" || len(p.Tasks) != 2 {
		t.Errorf("ok = %v, problem = %q, plan = %+v", ok, problem, p)
	}
	if got := Strip(text); got != "I'll write a ```task-plan block below." {
		t.Errorf("Strip = %q", got)
	}
}

func TestInspect_InvalidJSON(t *testing.T) {
	_, ok, problem := Inspect(block(`{"tasks": [{"key": "a" "title": "x"}]}`), 0)
	if ok {
		t.Error("ok = true, want false")
	}
	if !strings.Contains(problem, "invalid character") || !strings.Contains(problem, "line 1, column") {
		t.Errorf("problem = %q", problem)
	}
}

func TestInspect_WrongType(t *testing.T) {
	_, _, problem := Inspect(block(`{"tasks": [{"key": "a", "repositories": "acme/api"}]}`), 0)
	if !strings.Contains(problem, `"tasks.0.repositories" is a string, want an array of strings`) {
		t.Errorf("problem = %q", problem)
	}
}

// An older readable plan is still returned when the newest block is broken,
// alongside the newest block's problem.
func TestInspect_OlderPlanAndNewerProblem(t *testing.T) {
	p, ok, problem := Inspect(block(validPlan)+"\n"+block(`{"tasks": []}`), 0)
	if !ok || len(p.Tasks) != 2 || problem != "the plan has no Tasks" {
		t.Errorf("ok = %v, problem = %q", ok, problem)
	}
}

func task(key, title string, repos ...string) string {
	q := make([]string, len(repos))
	for i, r := range repos {
		q[i] = `"` + r + `"`
	}
	return `{"key": "` + key + `", "title": "` + title + `", "repositories": [` + strings.Join(q, ",") + `]}`
}

func edge(from, to, when, reason string) string {
	return `{"from": "` + from + `", "to": "` + to + `", "when": "` + when + `", "reason": "` + reason + `"}`
}

func planJSON(tasks []string, edges ...string) string {
	return `{"tasks": [` + strings.Join(tasks, ",") + `], "edges": [` + strings.Join(edges, ",") + `]}`
}

func TestInspect_Rules(t *testing.T) {
	a, b, c := task("a", "A", "acme/x"), task("b", "B", "acme/x"), task("c", "C", "acme/x")
	ab := edge("a", "b", "merge", "r")
	cases := []struct {
		name, json string
		maxTasks   int
		want       string
	}{
		{"no tasks", `{"tasks": []}`, 5, "the plan has no Tasks"},
		{"one task", planJSON([]string{a}), 5, "a plan needs at least 2 Tasks; write a task-spec for one"},
		{"too many", planJSON([]string{a, b, c}), 2, "the plan has 3 Tasks; at most 2"},
		{"empty key", planJSON([]string{a, task("  ", "B", "acme/x")}), 5, "Task 2: key is empty"},
		{"long key", planJSON([]string{a, task(strings.Repeat("é", 41), "B", "acme/x")}), 5, "Task 2: key is longer than 40 characters"},
		{"duplicate key", planJSON([]string{a, task("a", "B", "acme/x")}), 5, "Task a: key is used twice"},
		{"empty title", planJSON([]string{a, task("b", " ", "acme/x")}), 5, "Task b: title is empty"},
		{"long title", planJSON([]string{a, task("b", strings.Repeat("é", 101), "acme/x")}), 5, "Task b: title is longer than 200 characters"},
		{"no repositories", planJSON([]string{a, task("b", "B")}), 5, "Task b: no repositories"},
		{"repository twice", planJSON([]string{a, task("b", "B", "acme/x", "Acme/X")}), 5, "Task b: Acme/X is listed twice"},
		{"unknown from", planJSON([]string{a, b}, edge("z", "y", "merge", "r")), 5, "edge z → y: z is not a Task of the plan"},
		{"unknown to", planJSON([]string{a, b}, edge("a", "y", "merge", "r")), 5, "edge a → y: y is not a Task of the plan"},
		{"self edge", planJSON([]string{a, b}, edge("a", "a", "merge", "r")), 5, "edge a → a: a Task can't wait for itself"},
		{"when", planJSON([]string{a, b}, edge("a", "b", "deploy", "r")), 5, `edge a → b: when must be "merge"`},
		{"empty reason", planJSON([]string{a, b}, edge("a", "b", "merge", " ")), 5, "edge a → b: reason is empty"},
		{"long reason", planJSON([]string{a, b}, edge("a", "b", "merge", strings.Repeat("é", 201))), 5, "edge a → b: reason is longer than 200 characters"},
		{"edge twice", planJSON([]string{a, b}, ab, ab), 5, "edge a → b: listed twice"},
		{"cycle", planJSON([]string{a, b, c}, edge("c", "a", "merge", "r"), ab, edge("b", "c", "merge", "r")), 5, "the edges form a cycle: a → b → c → a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ok, problem := Inspect(block(tc.json), tc.maxTasks)
			if ok || problem != tc.want {
				t.Errorf("ok = %v, problem = %q, want %q", ok, problem, tc.want)
			}
		})
	}
}

// The cycle is written from the Task the search reaches twice, not from the
// first Task of the plan.
func TestInspect_CycleWrittenFromTaskReachedTwice(t *testing.T) {
	a, b, c := task("a", "A", "acme/x"), task("b", "B", "acme/x"), task("c", "C", "acme/x")
	_, _, problem := Inspect(block(planJSON([]string{a, b, c},
		edge("a", "b", "merge", "r"), edge("b", "c", "merge", "r"), edge("c", "b", "merge", "r"))), 0)
	if want := "the edges form a cycle: b → c → b"; problem != want {
		t.Errorf("problem = %q, want %q", problem, want)
	}
}

func TestInspect_MaxTasksZeroSkipsCount(t *testing.T) {
	var tasks []string
	for _, k := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		tasks = append(tasks, task(k, k, "acme/x"))
	}
	if p, ok, problem := Inspect(block(planJSON(tasks)), 0); !ok || problem != "" || len(p.Tasks) != 7 {
		t.Errorf("ok = %v, problem = %q", ok, problem)
	}
}

func TestInspect_NoBlock(t *testing.T) {
	if _, ok, problem := Inspect("just prose", 5); ok || problem != "" {
		t.Errorf("ok = %v, problem = %q", ok, problem)
	}
}

func TestStrip(t *testing.T) {
	text := "Before.\n\n" + block(validPlan) + "\n\nMiddle.\n\n" + block(`{}`) + "\n\n```task-spec\n{}\n```"
	if got := Strip(text); got != "Before.\n\n\n\nMiddle.\n\n\n\n```task-spec\n{}\n```" {
		t.Errorf("Strip = %q", got)
	}
}

func TestLastStart(t *testing.T) {
	if LastStart("none") != -1 {
		t.Error("LastStart without a block != -1")
	}
	text := "x\n" + block(validPlan)
	if LastStart(text) != 2 {
		t.Errorf("LastStart = %d, want 2", LastStart(text))
	}
}

// A key holding a newline is quoted on one line.
func TestInspect_ProblemIsOneLine(t *testing.T) {
	_, _, problem := Inspect(block(planJSON([]string{
		`{"key": "a\nb", "title": " ", "repositories": ["acme/x"]}`, task("c", "C", "acme/x")})), 0)
	if want := "Task a b: title is empty"; problem != want {
		t.Errorf("problem = %q, want %q", problem, want)
	}
}

// Keys are matched as written, as deployment-server's ValidatePlan matches
// them: "api " and "api" are two keys, and an edge must name one exactly.
func TestInspect_KeysUntrimmed(t *testing.T) {
	two := `{"tasks":[{"key":"api ","title":"A","repositories":["o/a"]},{"key":"api","title":"B","repositories":["o/b"]}],"edges":[]}`
	if _, ok, problem := Inspect(block(two), 0); !ok || problem != "" {
		t.Errorf("two keys differing by a space: ok %v, problem %q", ok, problem)
	}
	edge := `{"tasks":[{"key":"api ","title":"A","repositories":["o/a"]},{"key":"web","title":"B","repositories":["o/b"]}],"edges":[{"from":"api","to":"web","when":"merge","reason":"r"}]}`
	if _, _, problem := Inspect(block(edge), 0); problem != "edge api → web: api is not a Task of the plan" {
		t.Errorf("edge naming a trimmed key: problem %q", problem)
	}
}
