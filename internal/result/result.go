// Package result defines the /result.json schema and writing semantics.
//
// See docs/CONTRACT.md for the full output spec.
package result

import (
	"encoding/json"
	"os"
	"unicode/utf8"
)

// schemaVersion is bumped on breaking changes to the result.json shape.
const schemaVersion = 1

// defaultAgentType is the fallback used when the caller hasn't populated
// Outcome.AgentType — namely the pre-config WriteFailure paths in main,
// which fire before AGENT_TYPE has been read from the environment. The
// orchestrator (agent.Run) always sets AgentType from cfg.AgentType
// explicitly, so on the happy path this constant is unused.
const defaultAgentType = "claude-code"

// Exit codes per docs/CONTRACT.md.
const (
	ExitSuccess          = 0
	ExitExecutionFailure = 1
	ExitAuthFailure      = 2
	ExitCancelled        = 3
	ExitTimeout          = 4
)

// Status values per docs/CONTRACT.md.
type Status string

const (
	StatusSuccess   Status = "success"
	StatusFailure   Status = "failure"
	StatusCancelled Status = "cancelled"
	StatusTimeout   Status = "timeout"
)

// Outcome is the structured result of an agent run.
type Outcome struct {
	SchemaVersion  int        `json:"schema_version"`
	AgentType      string     `json:"agent_type"`
	AgentVersion   string     `json:"agent_version"`
	Status         Status     `json:"status"`
	ChangesSummary string     `json:"changes_summary"`
	FilesChanged   []string   `json:"files_changed"`
	TokenUsage     TokenUsage `json:"token_usage"`
	Turns          int        `json:"turns"`

	// CostUSD is the agent-reported total run cost in US dollars, when the
	// agent emits one. Claude Code's stream-json result event carries
	// total_cost_usd; Codex reports token usage only, so this stays nil for
	// Codex runs (downstream estimates from token counts + published rates).
	// Pointer so an unreported cost (nil) stays distinct from a real $0.00.
	CostUSD *float64 `json:"cost_usd,omitempty"`

	Error string `json:"error,omitempty"`

	// Model is the actual model identifier the agent reported using
	// (e.g., "claude-opus-4-7"). Captured from the agent's output
	// stream — for Claude Code, the system.init event of its
	// stream-json. Distinct from cfg.Model (the user-requested value),
	// which may be empty when the user picked the server-side default
	// or which Claude Code may have routed differently. Empty when the
	// agent never reported one (e.g., crashed before init).
	Model string `json:"model,omitempty"`

	// StartedAt is the unix-second timestamp captured just before the
	// agent subprocess was started. Pairs with EndedAt to make
	// wall-clock duration self-describing on the result file rather
	// than implicit in surrounding Job timestamps.
	StartedAt int64 `json:"started_at,omitempty"`

	// EndedAt is the unix-second timestamp captured when the agent
	// subprocess exited (any path: success, failure, cancelled,
	// timeout).
	EndedAt int64 `json:"ended_at,omitempty"`

	// DeniedHosts is the dedup-sorted list of hostnames the in-process
	// CONNECT proxy refused because they weren't on the agent's
	// allowlist. Surfaced so the consumer (the runner / dashboard) can
	// tell the user "your task tried to reach X but it was blocked —
	// add it to your allowlist if expected." Empty / omitted when no
	// denies happened. Other proxy deny categories (IP literal,
	// non-443 port, non-CONNECT method, private-IP block) are
	// deliberately not included; those represent agent bugs or
	// security-gate violations rather than allowlist gaps.
	DeniedHosts []string `json:"denied_hosts,omitempty"`

	// PRTitle is the agent-produced short title intended for use as the
	// pull request's title. The agent's system prompt asks for ≤72
	// chars (Conventional Commits + GitHub's PR title soft limit);
	// Write enforces a hard cap of prTitleMaxRunes runes with an
	// ellipsis suffix so consumers never see a runaway-length title
	// even when the agent ignores the instruction.
	//
	// Distinct from ChangesSummary, which is longer and describes
	// what + why. PRTitle is title-shaped (imperative mood, one line).
	PRTitle string `json:"pr_title,omitempty"`

	// VerifyResult captures the in-container build/test check the agent
	// runs before declaring done (Tasks self-verification). Nil/omitted
	// until the agent-output parser populates it; the runner gates
	// CommitAndPush on VerifyResult.Passed when present. See
	// PLAN_tasks_verification.md.
	VerifyResult *VerifyResult `json:"verify_result,omitempty"`

	// ReviewResult is what a review-mode run found. Nil for every other
	// mode, and for a review that produced no parseable trailer.
	ReviewResult *ReviewResult `json:"review_result,omitempty"`

	// QAResult is what a qa-mode run concluded. Nil for every other mode;
	// present on every qa-mode outcome, including failures.
	QAResult *QAResult `json:"qa_result,omitempty"`

	// ReviewEffort is the reasoning effort a review-mode run asked its agent
	// for (config.ReviewEffortLevels), or "" for the model's default. Set on
	// every review-mode outcome agent.Run returns and nil — so omitted — in
	// every other mode. A pointer so "" (default effort) still appears in a
	// review's result.json.
	ReviewEffort *string `json:"review_effort,omitempty"`

	// ExitCode is the classified exit code (see Exit* constants:
	// 0 success, 1 generic execution failure, 2 auth/rate-limit,
	// 3 cancelled, 4 timeout). agentbox's process exits with this
	// value AND emits it in result.json, so consumers that ignore
	// the container's wait exit code don't lose the failure class.
	ExitCode int `json:"exit_code"`
}

type TokenUsage struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	CacheReadTokens int `json:"cache_read_tokens"`
	// CacheCreationTokens is the cache-write input tokens (Claude bills these
	// at ~1.25x the base input rate, separately from input/cache_read). Zero
	// for Codex, whose cached tokens are a subset of input_tokens, not a
	// separately-billed bucket.
	CacheCreationTokens int `json:"cache_creation_tokens"`
}

// VerifyResult is the structured outcome of the agent's in-container
// build/test verification. Ran is false when no verify ran (no
// detectable build command, or the agent judged it unnecessary), in
// which case SkippedReason carries a one-liner. When Ran is true, Passed
// reflects the verify command's exit status and the *Tail fields carry
// the (capped) command output for debugging and Re-run-with-feedback.
// A multi-repository run verifies once per repository, so the single
// Command/Passed pair can only ever describe one of them. Steps carries the
// per-repository detail; the top-level fields remain the ROLLUP (the command
// the agent considers representative, and passed = every step passed) so a
// consumer that predates Steps behaves exactly as it did before.
type VerifyResult struct {
	Ran           bool   `json:"ran"`
	Passed        bool   `json:"passed"`
	Command       string `json:"command,omitempty"`
	DurationMs    int64  `json:"duration_ms,omitempty"`
	StdoutTail    string `json:"stdout_tail,omitempty"`
	StderrTail    string `json:"stderr_tail,omitempty"`
	SkippedReason string `json:"skipped_reason,omitempty"`

	// Steps is the per-repository breakdown, reported by the agent in its
	// <verify> trailer. Omitted by agents (and older prompts) that report a
	// single rollup only.
	Steps []VerifyStep `json:"steps,omitempty"`

	// PreExisting is set by agentbox — never by the agent — after replaying
	// every failed step on the commit each repository was checked out at
	// when agentbox started. True only when EVERY failed step also failed on
	// that baseline, i.e. the run did not introduce the failure. The runner
	// uses it to push and open the PR anyway instead of discarding the work,
	// surfacing the failure in the job log and PR body instead.
	//
	// A step whose baseline could not be established (BaselineRan false)
	// never contributes, so an unknown baseline keeps the gate closed.
	PreExisting bool `json:"pre_existing,omitempty"`
}

// VerifyStep is one repository's verification within a run: what was run,
// whether it passed, and — for a failure — whether the same command also
// failed on the repository's start-of-run commit.
//
// The baseline fields are populated by agentbox's replay, not by the agent.
// BaselineRan false means no baseline could be established (no recorded start
// commit, an unresolvable repo path, a worktree that could not be created, a
// replay that errored, or one that hit a timeout) and is deliberately
// indistinguishable from "we don't know" — the consumer must treat it as a
// genuine failure.
type VerifyStep struct {
	// Repo is the repository directory relative to WORK_DIR as the agent
	// sees it, e.g. "0-acme/api".
	Repo       string `json:"repo,omitempty"`
	Command    string `json:"command,omitempty"`
	Passed     bool   `json:"passed"`
	StdoutTail string `json:"stdout_tail,omitempty"`
	StderrTail string `json:"stderr_tail,omitempty"`

	BaselineRan        bool   `json:"baseline_ran,omitempty"`
	BaselinePassed     bool   `json:"baseline_passed,omitempty"`
	BaselineStderrTail string `json:"baseline_stderr_tail,omitempty"`

	// The recheck fields are populated by agentbox's rerun of a PASSING
	// step's command on a snapshot of the final code, after the agent
	// finished — never by the agent. RecheckRan false means no recheck ran
	// to an exit status (no RUN_DEADLINE, budget exhausted, an error).
	// RecheckTail is the output's end when the recheck failed.
	RecheckRan    bool   `json:"recheck_ran,omitempty"`
	RecheckPassed bool   `json:"recheck_passed,omitempty"`
	RecheckTail   string `json:"recheck_tail,omitempty"`
}

// Path returns the destination for result.json — $RESULT_PATH or the
// default. See docs/CONTRACT.md for bind-mount guidance.
func Path() string {
	if p := os.Getenv("RESULT_PATH"); p != "" {
		return p
	}
	return "/tmp/result.json"
}

// prTitleMaxRunes is the hard cap enforced on Outcome.PRTitle at Write
// time. Matches the soft cap requested in the agent's system prompt
// (Conventional Commits + GitHub's PR title soft limit). When the
// agent ignores the soft cap and emits a longer title, Write truncates
// and appends a single ellipsis rune so consumers never see a runaway
// title.
const prTitleMaxRunes = 72

// Write serializes the Outcome as JSON. SchemaVersion is overwritten;
// AgentType falls back to "claude-code" only when the caller didn't
// populate it (so pre-config WriteFailure paths still emit a value);
// PRTitle is hard-capped to prTitleMaxRunes runes; the rest of the
// fields pass through.
func Write(o Outcome) error {
	o.SchemaVersion = schemaVersion
	if o.AgentType == "" {
		o.AgentType = defaultAgentType
	}
	if o.FilesChanged == nil {
		o.FilesChanged = []string{}
	}
	o.PRTitle = capPRTitle(o.PRTitle)

	data, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(Path(), append(data, '\n'), 0o644)
}

// capPRTitle enforces the prTitleMaxRunes cap with ellipsis. Operates
// on runes so multi-byte titles aren't cut mid-codepoint. Returns the
// input unchanged when already within budget or empty.
func capPRTitle(s string) string {
	if s == "" {
		return s
	}
	if utf8.RuneCountInString(s) <= prTitleMaxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:prTitleMaxRunes-1]) + "…"
}

// WriteFailure writes an Outcome for a pre-execution failure where the
// agent never ran. Summary is optional.
func WriteFailure(err error, summary string) error {
	return Write(Outcome{
		Status:         StatusFailure,
		ChangesSummary: summary,
		Error:          err.Error(),
		ExitCode:       ExitExecutionFailure,
	})
}

// WriteReviewFailure is WriteFailure for a review run that never reached the
// agent: the outcome carries a review_result whose coverage names the failure
// for every parameter, so the consumer records "not checked, because X"
// rather than finding no review at all.
func WriteReviewFailure(err error, coverage []ReviewCoverage) error {
	return Write(Outcome{
		Status:   StatusFailure,
		Error:    err.Error(),
		ExitCode: ExitExecutionFailure,
		ReviewResult: &ReviewResult{
			Findings: []ReviewFinding{},
			Coverage: coverage,
		},
	})
}
