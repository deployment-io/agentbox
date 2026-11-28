package chatblocks

import (
	"testing"

	"github.com/deployment-io/agentbox/internal/agent"
)

type sink struct {
	agent.InteractiveSink // unused methods panic
	calls                 []string
}

func (s *sink) ForwardSpecUpdate(sp agent.SpecSnapshot) error {
	s.calls = append(s.calls, "spec:"+sp.Title)
	return nil
}
func (s *sink) ForwardSpecProblem(p string) error {
	s.calls = append(s.calls, "spec-problem")
	return nil
}
func (s *sink) ForwardPlanUpdate(p agent.PlanSnapshot) error {
	s.calls = append(s.calls, "plan:"+p.Tasks[0].Key)
	return nil
}
func (s *sink) ForwardPlanProblem(p string) error {
	s.calls = append(s.calls, "plan-problem:"+p)
	return nil
}

const (
	specBlock = "```task-spec\n{\"title\":\"T\",\"goal\":\"G\"}\n```"
	planBlock = "```task-plan\n" + `{"tasks":[{"key":"a","title":"A","repositories":["o/x"]},{"key":"b","title":"B","repositories":["o/x"]}],"edges":[]}` + "\n```"
)

func TestForward_LaterBlockWins(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       string
	}{
		{"spec only", specBlock, "spec:T"},
		{"plan only", planBlock, "plan:a"},
		{"plan after spec", specBlock + "\n" + planBlock, "plan:a"},
		{"spec after plan", planBlock + "\n" + specBlock, "spec:T"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &sink{}
			Forward(s, tc.text, 5)
			if len(s.calls) != 1 || s.calls[0] != tc.want {
				t.Errorf("calls = %q, want [%s]", s.calls, tc.want)
			}
		})
	}
}

func TestForward_PlanProblemUsesMaxTasks(t *testing.T) {
	s := &sink{}
	Forward(s, planBlock, 1)
	if len(s.calls) != 1 || s.calls[0] != "plan-problem:the plan has 2 Tasks; at most 1" {
		t.Errorf("calls = %q", s.calls)
	}
}

func TestStrip_AllBlocks(t *testing.T) {
	text := "Prose.\n\n" + specBlock + "\n\n" + planBlock + "\n\n<repo-suggestion>\n{}\n</repo-suggestion>"
	if got := Strip(text); got != "Prose." {
		t.Errorf("Strip = %q", got)
	}
}
