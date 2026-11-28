// Package chatblocks handles the machine-only blocks an interactive agent
// writes into a completed message — ```task-spec```, ```task-plan``` and
// <repo-suggestion> — the same way for every driver: forward what they
// carry to the sink, and strip them from the chat text.
package chatblocks

import (
	"github.com/deployment-io/agentbox/internal/agent"
	"github.com/deployment-io/agentbox/internal/fenced"
	"github.com/deployment-io/agentbox/internal/plan"
	"github.com/deployment-io/agentbox/internal/reposuggestion"
	"github.com/deployment-io/agentbox/internal/spec"
)

// Forward forwards the task-spec or task-plan text carries, and its
// repo-suggestion. A message carrying both a task-spec and a task-plan
// forwards only the one whose newest block starts later in text: the agent
// replaced the other. maxPlanTasks caps a plan's Tasks (0: no cap).
func Forward(sink agent.InteractiveSink, text string, maxPlanTasks int) {
	if plan.LastStart(text) > spec.LastStart(text) {
		forwardPlan(sink, text, maxPlanTasks)
	} else {
		forwardSpec(sink, text)
	}
	if rs, ok := reposuggestion.Extract(text); ok {
		_ = sink.ForwardRepoSuggestion(rs)
	}
}

func forwardSpec(sink agent.InteractiveSink, text string) {
	s, ok, problem := spec.Inspect(text)
	if ok {
		_ = sink.ForwardSpecUpdate(s)
	}
	if problem != "" {
		_ = sink.ForwardSpecProblem(problem)
	}
}

func forwardPlan(sink agent.InteractiveSink, text string, maxPlanTasks int) {
	p, ok, problem := plan.Inspect(text, maxPlanTasks)
	if ok {
		_ = sink.ForwardPlanUpdate(p)
	}
	if problem != "" {
		_ = sink.ForwardPlanProblem(problem)
	}
}

// Strip removes every task-spec, task-plan and repo-suggestion block from
// text, leaving the user-facing prose.
func Strip(text string) string {
	return reposuggestion.Strip(plan.Strip(spec.Strip(text)))
}

// NewStreamFilter returns a filter for a driver's streamed deltas that hides
// task-plan blocks as they arrive, so a plan's JSON never shows in the chat
// (the completed message is stripped by Strip, but consumers keep the
// streamed chunks). Task-spec and repo-suggestion blocks stream as before.
func NewStreamFilter() *fenced.StreamFilter {
	return plan.NewStreamFilter()
}
