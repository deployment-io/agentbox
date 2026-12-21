// Package config loads and validates the agentbox environment contract.
//
// See docs/CONTRACT.md for the full input spec.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const defaultNoActivityTimeout = 10 * time.Minute

// MCPSocketEnv names the env var carrying the runner's per-task MCP tool
// socket path. Load reads it into Config.MCPSocket; a driver that wires MCP
// outside BuildArgs — and so has no *Config in hand — reads the env var
// itself, from here, so the name is spelled once.
const MCPSocketEnv = "MCP_TOOL_RPC_SOCKET"

// Agent execution modes, selected via the AGENT_MODE env var.
const (
	// ModeBatch is the default fire-and-forget mode: one
	// `claude -p "<STEP_PROMPT>"`, one /result.json, exit.
	ModeBatch = "batch"
	// ModeInteractive keeps the container alive for a long-lived,
	// bidirectional stream-json session driven by user messages over a
	// pipe (see internal/agent/interactive.go). Used by repo-aware chat.
	ModeInteractive = "interactive"
	// ModeReview reviews the diff an implement run produced against the
	// Task's spec and reports findings as a <review> trailer. One agent
	// run, no STEP_PROMPT: the work item is the diff itself, computed by
	// internal/review from REVIEW_BASE_COMMITS.
	//
	// A review run reads NOTHING a previous run wrote — no result.json, no
	// progress.json, no message records, no transcript. Its prompt is the
	// diff, the spec and the pass list, and nothing else. The runner
	// enforces this structurally as well (it moves the implementer's output
	// directory out of the work dir before the round), so the guarantee
	// does not rest on restraint here.
	ModeReview = "review"
	// ModeQA checks a Task's acceptance criteria against live static-site
	// previews in a real browser, through the runner's preview tools over
	// MCP, and reports the outcome as a <qa> trailer. One agent run, no
	// STEP_PROMPT: internal/qa builds the prompt from QA_SPEC and
	// QA_REPOSITORIES (and, with QA_TARGET=production, QA_URLS: the sites
	// already live in production, checked report-only with nothing deployed).
	//
	// A QA run is BLIND. It is given no diff, no implementer summary and no
	// repository — during the stages the change is uncommitted in the working
	// tree, so any repository access would show it through git. Its WORK_DIR
	// holds only the read-only /work/context; it deploys previews by
	// repository name and the runner builds them from its own hidden copy.
	ModeQA = "qa"
)

// QA_TARGET values: what a QA run checks.
const (
	// QATargetPreview deploys a preview of each repository and checks it.
	// The default when QA_TARGET is unset.
	QATargetPreview = "preview"
	// QATargetProduction checks the sites already live in production at
	// QA_URLS. Report-only: nothing is deployed, and the browser blocks
	// every request that would change data.
	QATargetProduction = "production"
)

// Config captures the validated inputs for one agentbox run.
type Config struct {
	StepPrompt           string
	WorkDir              string
	PreviousStepsSummary string
	Model                string
	MaxTurns             string
	AgentType            string
	AgentVersion         string

	// TokenBudget is the cumulative input+output token cap for one run, 0
	// when unset (uncapped). Enforced agentbox-side by the Run loop's
	// limit watcher for agents whose CLI lacks a native budget flag (e.g.
	// Codex); Claude Code reports usage only at the end, so the watcher
	// never preempts it.
	TokenBudget int

	// RunDeadline is when the runner stops waiting for this container. From
	// RUN_DEADLINE (Unix seconds); zero when absent or unreadable. It bounds
	// agentbox's verify recheck, which runs nothing without one.
	RunDeadline time.Time

	// Mode is batch (default), interactive, review or qa — see the Mode*
	// constants. From AGENT_MODE.
	Mode string

	// ReviewSpec is what the diff is reviewed AGAINST: the Task's structured
	// spec as JSON, or its prose description when it has no spec. Passed
	// through to the review prompt verbatim — agentbox does not interpret
	// it, because a spec is for the reviewer to read, not for agentbox to
	// parse. From REVIEW_SPEC.
	ReviewSpec string

	// ReviewPasses names the focused passes to run, in order, e.g.
	// ["security", "correctness"]. From the comma-separated REVIEW_PASSES.
	// Empty falls back to security and correctness, which is the only set
	// this release ships.
	ReviewPasses []string

	// ReviewBaseCommits maps a repository directory (relative to WorkDir) to
	// its base commit: the commit the run started from or, when the run
	// continued an open pull request, the commit where its Task branch left
	// the base branch. THE BASELINE IS NOT HEAD: an implementer committing
	// its own work is supported, and diffing against HEAD after that would
	// show nothing at all. From the JSON object in REVIEW_BASE_COMMITS.
	ReviewBaseCommits map[string]string

	// ReviewRunBaseCommits maps each repository directory in
	// ReviewBaseCommits to the commit THIS run started from. The runner sends
	// it only on round 1 of a re-run that continued an open pull request, when
	// ReviewBaseCommits is the branch's merge base and the diff against it
	// also holds earlier runs' work. From the JSON object in
	// REVIEW_RUN_BASE_COMMITS, review mode only.
	//
	// Fail-open, and all or nothing: it only tells the reviewer where to
	// start, so malformed JSON, or a repository in ReviewBaseCommits with no
	// commit here, ignores the whole variable with a warning. Using part of
	// it would tell the reviewer the missing repositories did not change.
	// Keys not in ReviewBaseCommits are dropped.
	ReviewRunBaseCommits map[string]string

	// ReviewReadOnlyMounts reports that the RUNNER mounted every repository
	// read-only into this review container, so the working tree cannot be
	// written whatever the agent attempts. From REVIEW_READONLY_MOUNTS ("1"
	// or "true", case-insensitive).
	//
	// It exists because a harness's own sandbox can be worse than no sandbox:
	// Codex implements --sandbox read-only with bubblewrap, which cannot
	// create namespaces inside agentbox's container, so every command the
	// reviewer runs fails and the review examines nothing. When the mounts
	// carry the guarantee, the driver can drop that sandbox.
	//
	// Absent means a runner that predates read-only mounts, and the drivers
	// keep their own read-only enforcement: a review that cannot run is safer
	// than one that could write.
	ReviewReadOnlyMounts bool

	// ReviewCanRunCommands is not read from the environment. agent.Run sets it
	// after the write probe: true only when ReviewReadOnlyMounts survived the
	// probe AND the Driver's review run can actually run shell commands
	// (agent.Capabilities.ReviewCommands). The review prompt's build-and-test
	// sentence follows it, so the reviewer is never told it may run what its
	// harness will deny.
	ReviewCanRunCommands bool

	// ReviewVerifyResult is the IMPLEMENTER's self-reported build/test
	// outcome, as the runner read it out of the implement run's
	// result.json. From the JSON object in REVIEW_VERIFY_RESULT; nil when
	// the runner sent nothing, or sent something that would not parse.
	//
	// It is ADVISORY and nothing more. It is the implementing agent's claim
	// about its own work, which is exactly why the reviewer is told it AND
	// — when the repositories are provably read-only — allowed to run the
	// commands itself. A malformed value never fails the load: a review that
	// refused to start because a status line was unreadable would trade the
	// whole examination for a field that only adds context.
	//
	// This is the one thing from the implement run that reaches a review, and
	// it stays a RESULT: what ran and whether it passed. The implementer's
	// summary, its description of what it fixed and its transcript remain out,
	// because a reviewer shown "I fixed it" grades the claim instead of the
	// code.
	ReviewVerifyResult *ReviewVerifyResult

	// ReviewRound is the 1-based round number within one Step's Review
	// stage. Carried so the round can be named in logs and so a prompt can
	// say whether this is a first look or a re-check after fixes. From
	// REVIEW_ROUND.
	ReviewRound int

	// ReviewOpenFindings are the must-fix findings the PREVIOUS review round
	// left open, passed by the runner on rounds 2 and 3. From the JSON array
	// in REVIEW_OPEN_FINDINGS; empty on round 1.
	//
	// This is the reviewer's own previous output and NOTHING ELSE. The
	// implementer's summary, transcript and description of what it fixed stay
	// out of the review's input, because a reviewer shown "I fixed it" grades
	// the claim instead of the code — which is exactly how a Critical finding
	// gets waved through after a round that only added a comment.
	ReviewOpenFindings []ReviewOpenFinding

	// ReviewFixDiffs maps a repository directory (relative to WorkDir, the
	// same keys as ReviewBaseCommits) to a file holding the diff the LAST fix
	// run made to it — what changed since the previous review round, and
	// nothing else. From the JSON object in REVIEW_FIX_DIFFS, review mode
	// only; empty on round 1 and whenever the runner could not compute one.
	//
	// Fail-open: malformed JSON is ignored with a warning, and an entry whose
	// path is outside WorkDir or is not a readable file is dropped with one.
	// A review without fix diffs is simply a review of the whole change.
	ReviewFixDiffs map[string]string

	// ReviewEffort is the reasoning effort a review run asks its agent for:
	// one of ReviewEffortLevels, or "" for the model's default. From
	// REVIEW_EFFORT, review mode only — batch and interactive runs ignore it.
	// Each driver maps it onto its own CLI flag (claude --effort, codex -c
	// model_reasoning_effort=…, opencode --variant). An unrecognised value
	// is dropped with a warning rather than failing the load: the review
	// still runs, at the default effort.
	ReviewEffort string

	// QASpec is what a QA run checks the previews against: the same text the
	// runner stamps as the review spec — the Task's spec JSON or its
	// description, possibly prefixed with re-run instructions. internal/qa
	// finds the acceptance criteria in it. From QA_SPEC, qa mode only;
	// optional (no criteria means a smoke check).
	QASpec string

	// QARepositories are the repository directories (relative to /work, e.g.
	// "0-acme/website") a QA run deploys previews of. From the comma-separated
	// QA_REPOSITORIES, qa mode only; required unless QABackends has an entry.
	// They are names for the runner's deploy_static_site_preview tool — the
	// repositories themselves are not in a QA run's WORK_DIR.
	QARepositories []string

	// QABackends are the backend previews the runner deployed from the change
	// before a preview QA run: each one's URL and health URL, or why its deploy
	// failed. From the JSON array QA_BACKENDS, preview target only; optional.
	QABackends []QABackend

	// QAPreviews are every preview the runner deployed (or failed to deploy)
	// from the change before a preview QA run — static sites and backends —
	// with which backend previews each site preview was built to call. From
	// the JSON array QA_PREVIEWS, preview target only; optional. When set, the
	// run deploys nothing (QARepositories and QABackends are empty) and has
	// only the verify tools.
	QAPreviews []QAPreview

	// QAAPIRequestTool says the runner serves verify_api_request: it sets
	// QA_API_REQUEST_TOOL=1 for a QA_PREVIEWS run with a deployed backend
	// preview. True only when QA_API_REQUEST_TOOL is "1" and QATarget is
	// QATargetPreview; ignored otherwise.
	QAAPIRequestTool bool

	// QAAPISignInTool says the runner serves verify_api_sign_in: it sets
	// QA_API_SIGN_IN_TOOL=1 for a QA_PREVIEWS run with a backend preview that
	// has roles. True only when QA_API_SIGN_IN_TOOL is "1" and QATarget is
	// QATargetPreview; internal/qa uses it only with QAAPIRequestTool and a
	// backend entry with Roles.
	QAAPISignInTool bool

	// QAEvidence says QA cites the browser checks each criterion's verdict
	// rests on: the runner sets QA_EVIDENCE=1 for a QA round whose
	// verify_preview_rendered results carry check_id. True only when
	// QA_EVIDENCE is "1" and QATarget is QATargetPreview; ignored otherwise.
	QAEvidence bool

	// QATarget is what a QA run checks: QATargetPreview (previews it deploys
	// itself — the default) or QATargetProduction (the sites already live in
	// production, report-only, with the browser read-only). From QA_TARGET,
	// qa mode only; anything else fails the load.
	QATarget string

	// QAURLs maps every QARepositories entry to the https URL its production
	// site is live at. From the comma-separated "<repository>=<url>" entries
	// in QA_URLS; required when QATarget is production and not read
	// otherwise.
	QAURLs map[string]string

	// SessionID, when set, is forwarded to the agent as a stable session
	// identifier (claude --session-id) so the transcript persists on disk
	// and can be resumed after a container restart. From SESSION_ID.
	SessionID string

	// MaxBudgetUSD caps total spend for the run (claude --max-budget-usd).
	// Empty = uncapped. From MAX_BUDGET_USD.
	MaxBudgetUSD string

	// ReadOnly restricts the agent to read-only investigation. The driver
	// builds a tool allowlist and deliberately omits
	// --dangerously-skip-permissions, so the allowlist is enforced rather
	// than bypassed. From READ_ONLY.
	ReadOnly bool

	// AppendSystemPrompt is extra text appended to the agent's default
	// system prompt (claude --append-system-prompt). Loaded from the file
	// named by APPEND_SYSTEM_PROMPT_FILE — the CLI has no
	// --append-system-prompt-file flag, so agentbox reads the file and
	// passes the contents inline. Empty = none.
	AppendSystemPrompt string

	// MCPSocket is the container path of the runner's per-task MCP tool socket
	// (MCPSocketEnv). Set for the agent phase when the runner exposes
	// runner-executed tools; empty = no tool channel. Each driver points its
	// agent's MCP client at it via agent.BridgeCommand + the `mcp-bridge`
	// subcommand. Credentials stay in the runner; only intent crosses the socket.
	MCPSocket string

	// MaxPlanTasks is how many Tasks a task-plan block may have (interactive
	// mode). From AGENTBOX_MAX_PLAN_TASKS, a positive integer the runner sets;
	// unset or invalid = 0, no count check.
	MaxPlanTasks int

	// NoActivityTimeout is zero when the detector is disabled.
	NoActivityTimeout time.Duration

	// Exactly one of AnthropicDirect, Subscription, or Bedrock is populated.
	AnthropicDirect *AnthropicDirectCreds
	Subscription    *SubscriptionCreds
	Bedrock         *BedrockCreds
}

type AnthropicDirectCreds struct {
	APIKey string
}

// SubscriptionCreds is the Claude Code subscription (Pro/Max) OAuth path — a
// token from `claude setup-token`, passed as CLAUDE_CODE_OAUTH_TOKEN. Genuine
// Claude Code reads it from the inherited env; this only records that the path
// was chosen. See the runner's maybeApplyClaudeSubscriptionAuth.
type SubscriptionCreds struct {
	OAuthToken string
}

type BedrockCreds struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Region          string
}

// Load reads environment variables and validates the contract.
// Returns an error if required vars are missing or if the credential
// path is ambiguous (both set or neither set).
func Load() (*Config, error) {
	c := &Config{
		StepPrompt:           strings.TrimSpace(os.Getenv("STEP_PROMPT")),
		WorkDir:              envOr("WORK_DIR", "/work"),
		PreviousStepsSummary: os.Getenv("PREVIOUS_STEPS_SUMMARY"),
		Model:                os.Getenv("MODEL"),
		MaxTurns:             os.Getenv("MAX_TURNS"),
		AgentType:            envOr("AGENT_TYPE", "claude-code"),
		Mode:                 envOr("AGENT_MODE", ModeBatch),
		SessionID:            strings.TrimSpace(os.Getenv("SESSION_ID")),
		MaxBudgetUSD:         strings.TrimSpace(os.Getenv("MAX_BUDGET_USD")),
		ReadOnly:             parseBoolEnv("READ_ONLY"),
		MCPSocket:            strings.TrimSpace(os.Getenv(MCPSocketEnv)),
		MaxPlanTasks:         parsePositiveIntEnv("AGENTBOX_MAX_PLAN_TASKS"),
	}

	switch c.Mode {
	case ModeBatch, ModeInteractive, ModeReview, ModeQA:
	default:
		return nil, fmt.Errorf("invalid AGENT_MODE %q: must be %q, %q, %q or %q", c.Mode, ModeBatch, ModeInteractive, ModeReview, ModeQA)
	}

	// STEP_PROMPT is the batch-mode work item. Interactive mode receives
	// user turns over the message pipe, and review and qa mode build their
	// own prompts, so none of them requires it.
	if c.Mode == ModeBatch && c.StepPrompt == "" {
		return nil, fmt.Errorf("STEP_PROMPT is required")
	}

	if c.Mode == ModeReview {
		if err := c.loadReviewInputs(); err != nil {
			return nil, err
		}
	}

	if c.Mode == ModeQA {
		if err := c.loadQAInputs(); err != nil {
			return nil, err
		}
	}

	appendPrompt, err := loadAppendSystemPrompt()
	if err != nil {
		return nil, err
	}
	c.AppendSystemPrompt = appendPrompt

	if _, err := os.Stat(c.WorkDir); err != nil {
		return nil, fmt.Errorf("WORK_DIR %q is not accessible: %w", c.WorkDir, err)
	}

	c.AgentVersion = agentVersionForType(c.AgentType)

	timeout, err := parseNoActivityTimeout(os.Getenv("NO_ACTIVITY_TIMEOUT"))
	if err != nil {
		return nil, err
	}
	c.NoActivityTimeout = timeout

	// TOKEN_BUDGET is an optional integer cap; absent / malformed / negative
	// all resolve to 0 (uncapped). Strict validation isn't worth a hard
	// failure here — the limit watcher simply doesn't engage at 0.
	if tb, convErr := strconv.Atoi(os.Getenv("TOKEN_BUDGET")); convErr == nil && tb > 0 {
		c.TokenBudget = tb
	}

	c.RunDeadline = parseRunDeadline(os.Getenv("RUN_DEADLINE"))

	if err := c.loadCredentials(); err != nil {
		return nil, err
	}

	return c, nil
}

// defaultReviewPasses is the pass set used when REVIEW_PASSES is empty, or
// names no pass this image can run: security and correctness, so a runner
// that names no passes gets the review it always got. Every other parameter
// has a pass too; one the runner did not request is reported NotChecked with
// the reason "not requested for this review", never silently omitted.
var defaultReviewPasses = []string{"security", "correctness"}

// knownReviewPasses is every pass name this release can actually run. A pass
// must map to a review parameter, because the coverage record is per parameter:
// a pass with no parameter would run, cost a model call, and then have nowhere
// to report what it covered.
//
// Deliberately duplicated rather than imported from internal/review — review
// imports config, so the dependency cannot go the other way. Eight names is a
// small enough mirror to keep by hand; adding a pass means adding it here and
// to internal/review's parameterForPass. internal/review's
// TestConfigAndReviewAgreeOnThePassList pins the two lists to each other.
var knownReviewPasses = map[string]bool{
	"security":    true,
	"correctness": true,
	"spec":        true,
	"deploy":      true,

	"testing":         true,
	"performance":     true,
	"maintainability": true,
	"reliability":     true,
}

// KnownReviewPasses returns every pass name this release can run, for the
// cross-check test in internal/review (which can import config; config
// cannot import review).
func KnownReviewPasses() []string {
	out := make([]string, 0, len(knownReviewPasses))
	for p := range knownReviewPasses {
		out = append(out, p)
	}
	return out
}

func sortedKnownReviewPasses() []string {
	out := KnownReviewPasses()
	sort.Strings(out)
	return out
}

// ReviewOpenFinding is one must-fix finding a previous review round reported
// and that was still open when that round ended. The runner passes the list
// back in on the next round so the reviewer states, per finding, whether the
// problem is still in the code.
//
// Key is the identity: the runner matches the status the reviewer reports back
// against the key it handed over, so a finding cannot quietly change identity
// between rounds and read as a new, lower-severity one.
type ReviewOpenFinding struct {
	Key       string `json:"key"`
	Parameter string `json:"parameter"`
	Severity  string `json:"severity"`
	Location  string `json:"location"`
	What      string `json:"what"`
}

// ReviewVerifyResult is the implementer's own build/test result, forwarded to
// the review round so the reviewer knows what the implementer claims it ran.
// A subset of result.VerifyResult — the fields a reviewer can act on — and
// deliberately not that type: internal/result does not import config, and a
// review reads this as an input, not as a result it produced.
type ReviewVerifyResult struct {
	Ran           bool               `json:"ran"`
	Passed        bool               `json:"passed"`
	Command       string             `json:"command"`
	SkippedReason string             `json:"skipped_reason"`
	PreExisting   bool               `json:"pre_existing"`
	Steps         []ReviewVerifyStep `json:"steps"`
}

// ReviewVerifyStep is one repository's line of that result. RecheckRan and
// RecheckPassed are agentbox's own rerun of the command on the final code,
// not the implementer's claim.
type ReviewVerifyStep struct {
	Repo          string `json:"repo"`
	Command       string `json:"command"`
	Passed        bool   `json:"passed"`
	RecheckRan    bool   `json:"recheck_ran"`
	RecheckPassed bool   `json:"recheck_passed"`
}

// parseRunDeadline reads RUN_DEADLINE as Unix seconds. Absent, unreadable or
// non-positive is the zero time; whether it is still in the future is for
// the caller to judge when it needs it.
func parseRunDeadline(raw string) time.Time {
	secs, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || secs <= 0 {
		return time.Time{}
	}
	return time.Unix(secs, 0)
}

// logReviewVerifyCounts says how much of the implementer's result agentbox
// rechecked, once, when there are steps to count.
func logReviewVerifyCounts(w io.Writer, v *ReviewVerifyResult) {
	if v == nil || len(v.Steps) == 0 {
		return
	}
	var rechecked, passed int
	for _, s := range v.Steps {
		if s.RecheckRan {
			rechecked++
			if s.RecheckPassed {
				passed++
			}
		}
	}
	fmt.Fprintf(w, "[agentbox] review: implementer verify result: %d step(s), %d rechecked by agentbox (%d passed, %d failed)\n",
		len(v.Steps), rechecked, passed, rechecked-passed)
}

// parseReviewVerifyResult reads the JSON object in REVIEW_VERIFY_RESULT.
//
// Unlike REVIEW_OPEN_FINDINGS, a malformed value is IGNORED with a line on
// stderr rather than failing the load. The two carry different weight: an
// unreadable open-findings list would let a round report a change clean while
// must-fix problems still stand, whereas this is advisory context. Failing the
// review over it would discard the entire examination to protect a field the
// reviewer is explicitly told not to rely on.
func parseReviewVerifyResult(raw string) *ReviewVerifyResult {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	// Unmarshalling into a POINTER, not a value: a literal `null` is valid
	// JSON that leaves a value target zeroed and error-free, which would read
	// downstream as a genuine "ran: false" claim the runner never made. Into a
	// pointer it stays nil, and is ignored the same way an absent value is.
	var parsed *ReviewVerifyResult
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		fmt.Fprintf(os.Stderr, "[agentbox] review: ignoring unreadable REVIEW_VERIFY_RESULT: %v\n", err)
		return nil
	}
	if parsed == nil {
		fmt.Fprintf(os.Stderr, "[agentbox] review: ignoring null REVIEW_VERIFY_RESULT\n")
		return nil
	}
	return parsed
}

// loadReviewInputs reads and validates the REVIEW_* half of the contract.
//
// Only REVIEW_BASE_COMMITS is strictly required: without a baseline there is
// no diff, and a review of nothing would report a clean bill of health for
// work it never saw — the one failure mode a review must not have. Everything
// else has a defensible default.
func (c *Config) loadReviewInputs() error {
	c.ReviewSpec = strings.TrimSpace(os.Getenv("REVIEW_SPEC"))
	c.ReviewPasses = parseReviewPasses(os.Getenv("REVIEW_PASSES"))

	// Strict "1"/"true" only — not parseBoolEnv's looser set. This flag
	// RELAXES a driver's own sandbox, so anything that isn't an unambiguous
	// yes from the runner leaves the stricter path in place.
	c.ReviewReadOnlyMounts = parseStrictBoolEnv("REVIEW_READONLY_MOUNTS")

	// REVIEW_OPEN_FINDINGS is optional (round 1 has none), but malformed JSON
	// fails the load the way REVIEW_BASE_COMMITS does: the runner meant to
	// hand over open must-fix findings, and silently reviewing without them
	// would let a round report a change clean while the same problem stands.
	openFindings, err := parseReviewOpenFindings(os.Getenv("REVIEW_OPEN_FINDINGS"))
	if err != nil {
		return err
	}
	c.ReviewOpenFindings = openFindings

	c.ReviewVerifyResult = parseReviewVerifyResult(os.Getenv("REVIEW_VERIFY_RESULT"))
	logReviewVerifyCounts(os.Stderr, c.ReviewVerifyResult)

	c.ReviewFixDiffs = parseReviewFixDiffs(os.Getenv("REVIEW_FIX_DIFFS"), c.WorkDir)

	c.ReviewEffort = parseReviewEffort(os.Getenv("REVIEW_EFFORT"))

	raw := strings.TrimSpace(os.Getenv("REVIEW_BASE_COMMITS"))
	if raw == "" {
		return fmt.Errorf("REVIEW_BASE_COMMITS is required in %s mode", ModeReview)
	}
	commits := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &commits); err != nil {
		return fmt.Errorf("invalid REVIEW_BASE_COMMITS: %w", err)
	}
	for dir, sha := range commits {
		if strings.TrimSpace(dir) == "" || strings.TrimSpace(sha) == "" {
			return fmt.Errorf("REVIEW_BASE_COMMITS has an empty repository directory or commit")
		}
		// Every key is joined onto WORK_DIR and handed to git -C. A key
		// that escapes the work dir ("..", an absolute path) would point
		// the review at a repository outside the Step's workspace, so it
		// is rejected here rather than resolved.
		if !filepath.IsLocal(dir) {
			return fmt.Errorf("REVIEW_BASE_COMMITS key %q must be a path inside WORK_DIR", dir)
		}
	}
	if len(commits) == 0 {
		return fmt.Errorf("REVIEW_BASE_COMMITS names no repositories")
	}
	c.ReviewBaseCommits = commits
	c.ReviewRunBaseCommits = parseReviewRunBaseCommits(os.Getenv("REVIEW_RUN_BASE_COMMITS"), commits)

	// REVIEW_ROUND labels the round. Absent or unreadable means the first
	// one — a wrong label is not worth failing a review over.
	c.ReviewRound = 1
	if round, err := strconv.Atoi(strings.TrimSpace(os.Getenv("REVIEW_ROUND"))); err == nil && round > 0 {
		c.ReviewRound = round
	}
	return nil
}

// QABackend is one QA_BACKENDS entry: a backend preview the runner deployed
// (URL and HealthURL set) or one whose deploy failed (Error set).
type QABackend struct {
	Repository string
	URL        string
	HealthURL  string
	Error      string
}

// The QAPreview kinds: a static-site preview and a web-service preview.
const (
	QAPreviewSite    = "site"
	QAPreviewBackend = "backend"
)

// QAPreview is one QA_PREVIEWS entry: a preview the runner deployed (URL set,
// and HealthURL for a backend) or one whose deploy failed (Error set). A
// deployed site's ConnectedBackends are the backend entries' repositories it
// was built to call; its UnconnectedBackends are the run's other backends.
// A deployed backend's Roles are the roles deployment.io made a test user for,
// and ServesPages says its front page answered with a web page. A deployed
// site's BrowserRoles are the roles of its connected backends QA can sign in
// as in the browser (verify_preview_rendered's as); a deployed backend that
// serves pages may have BrowserRoles too, each a role of its own. A Companion
// backend (deployed or not) is not part of the change: an unchanged preview
// of Deployment, deployed from its production branch so the site previews can
// call it. A deployed site's BackendsNotDeployed are the variables it still
// has with no backend preview to point at.
type QAPreview struct {
	Repository          string
	Kind                string
	URL                 string
	HealthURL           string
	Error               string
	ConnectedBackends   []string
	UnconnectedBackends []string
	Roles               []QARole
	BrowserRoles        []QABrowserRole
	ServesPages         bool
	Companion           bool
	Deployment          string
	BackendsNotDeployed []QABackendNotDeployed
}

// QABackendNotDeployed is one backends_not_deployed item of a QA_PREVIEWS
// site entry: a variable of the site that still calls whatever API Preview
// configuration points it at, because deployment.io couldn't deploy a preview
// of its backend (Reason), and that API (may be empty).
type QABackendNotDeployed struct {
	Variable string `json:"variable"`
	API      string `json:"api"`
	Reason   string `json:"reason"`
}

// QARole is one role of a QA_PREVIEWS backend entry: a test user QA can sign
// in as with verify_api_sign_in, and what the role is for (may be empty).
type QARole struct {
	Name        string
	Description string
}

// QABrowserRole is one role of a QA_PREVIEWS entry's browser_roles: a test
// user of Backend (one of a site's connected backends, or a backend that
// serves pages itself) QA can sign in as on the entry's pages, and what the
// role is for (may be empty).
type QABrowserRole struct {
	Name        string
	Description string
	Backend     string
}

// The limits on a QA_PREVIEWS backend entry's roles (and on a site entry's
// browser roles, per backend).
const (
	maxQARoles                 = 10
	maxQARoleDescriptionLength = 200
)

// The limits on a QA_PREVIEWS companion's deployment and on a site entry's
// backends_not_deployed.
const (
	maxQADeploymentLength          = 200
	maxQABackendsNotDeployed       = 20
	maxQANotDeployedVariableLength = 128
	maxQANotDeployedAPILength      = 200
	maxQANotDeployedReasonLength   = 300
)

// qaRoleName is the form a role name takes.
var qaRoleName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// loadQAInputs reads and validates the QA_* half of the contract. REVIEW_*
// vars are not read in qa mode.
//
// QA_REPOSITORIES (or, for a preview run, a QA_BACKENDS or QA_PREVIEWS entry) and the MCP
// socket are required: a QA run with nothing to preview, or without the tools
// that deploy and drive the previews, cannot check anything, and saying so at
// load is better than an agent run that reports every criterion "not checked".
func (c *Config) loadQAInputs() error {
	c.QASpec = strings.TrimSpace(os.Getenv("QA_SPEC"))

	seen := map[string]bool{}
	for _, raw := range strings.Split(os.Getenv("QA_REPOSITORIES"), ",") {
		repo := strings.TrimSpace(raw)
		if repo == "" || seen[repo] {
			continue
		}
		// The name is handed to the runner's deploy tool as a directory under
		// /work. One that escapes it ("..", an absolute path) names something
		// that is not one of this Task's repositories.
		if !filepath.IsLocal(repo) {
			return fmt.Errorf("QA_REPOSITORIES entry %q must be a repository directory inside /work", repo)
		}
		seen[repo] = true
		c.QARepositories = append(c.QARepositories, repo)
	}

	c.QATarget = strings.TrimSpace(os.Getenv("QA_TARGET"))
	switch c.QATarget {
	case "":
		c.QATarget = QATargetPreview
	case QATargetPreview, QATargetProduction:
	default:
		return fmt.Errorf("invalid QA_TARGET %q: must be %q or %q", c.QATarget, QATargetPreview, QATargetProduction)
	}
	if c.QATarget == QATargetPreview {
		backends, err := parseQABackends(os.Getenv("QA_BACKENDS"))
		if err != nil {
			return err
		}
		c.QABackends = backends
		if strings.TrimSpace(os.Getenv("QA_PREVIEWS")) != "" {
			// The runner deployed everything itself: there is nothing left for
			// the run to deploy, and nothing else to be told about.
			if strings.TrimSpace(os.Getenv("QA_REPOSITORIES")) != "" || strings.TrimSpace(os.Getenv("QA_BACKENDS")) != "" {
				return fmt.Errorf("QA_PREVIEWS must not be set together with QA_REPOSITORIES or QA_BACKENDS")
			}
			previews, err := parseQAPreviews(os.Getenv("QA_PREVIEWS"))
			if err != nil {
				return err
			}
			c.QAPreviews = previews
		}
		c.QAAPIRequestTool = os.Getenv("QA_API_REQUEST_TOOL") == "1"
		c.QAAPISignInTool = os.Getenv("QA_API_SIGN_IN_TOOL") == "1"
		c.QAEvidence = os.Getenv("QA_EVIDENCE") == "1"
	}
	if len(c.QARepositories) == 0 && len(c.QABackends) == 0 && len(c.QAPreviews) == 0 {
		return fmt.Errorf("QA_REPOSITORIES is required in %s mode", ModeQA)
	}
	if c.MCPSocket == "" {
		return fmt.Errorf("%s is required in %s mode: QA deploys and checks previews through the runner's tools", MCPSocketEnv, ModeQA)
	}
	if c.QATarget == QATargetProduction {
		urls, err := parseQAURLs(os.Getenv("QA_URLS"), c.QARepositories)
		if err != nil {
			return err
		}
		c.QAURLs = urls
	}
	return nil
}

// parseQABackends reads QA_BACKENDS: a JSON array with one entry per backend
// the runner deployed, {"repository","url","health_url"}, or one whose deploy
// failed, {"repository","error"}. The repository is a directory inside /work
// (as QA_REPOSITORIES' are), each URL follows QA_URLS' rules, and no
// repository appears twice. Blank is no backends.
func parseQABackends(raw string) ([]QABackend, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var entries []struct {
		Repository string `json:"repository"`
		URL        string `json:"url"`
		HealthURL  string `json:"health_url"`
		Error      string `json:"error"`
	}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("QA_BACKENDS must be a JSON array of backend entries: %v", err)
	}
	seen := map[string]bool{}
	var backends []QABackend
	for i, e := range entries {
		b := QABackend{
			Repository: strings.TrimSpace(e.Repository),
			URL:        strings.TrimSpace(e.URL),
			HealthURL:  strings.TrimSpace(e.HealthURL),
			Error:      strings.TrimSpace(e.Error),
		}
		name := fmt.Sprintf("QA_BACKENDS entry %d (%q)", i+1, b.Repository)
		if b.Repository == "" || !filepath.IsLocal(b.Repository) {
			return nil, fmt.Errorf("%s must name a repository directory inside /work", name)
		}
		if seen[b.Repository] {
			return nil, fmt.Errorf("%s repeats repository %q", name, b.Repository)
		}
		seen[b.Repository] = true
		deployed := b.URL != "" || b.HealthURL != ""
		switch {
		case deployed && b.Error != "":
			return nil, fmt.Errorf("%s must have either url and health_url or error, not both", name)
		case deployed:
			if problem := qaURLProblem(b.URL); problem != "" {
				return nil, fmt.Errorf("%s: the url %s", name, problem)
			}
			if problem := qaURLProblem(b.HealthURL); problem != "" {
				return nil, fmt.Errorf("%s: the health_url %s", name, problem)
			}
		case b.Error == "":
			return nil, fmt.Errorf("%s must have url and health_url, or error", name)
		}
		backends = append(backends, b)
	}
	return backends, nil
}

// parseQAPreviews reads QA_PREVIEWS: a JSON array with one entry per preview
// the runner deployed, {"repository","kind","url"} (plus "health_url" for a
// backend, and "connected_backends"/"unconnected_backends" for a site), or one
// whose deploy failed, {"repository","kind","error"}. The repository is a
// directory inside /work, kind is "site" or "backend", each URL follows
// QA_URLS' rules, no (repository, kind) appears twice, and every backend a
// site names is a backend entry of the array, in at most one of its lists. A
// backend entry with a url may have "roles" (checkQARoles) and
// "serves_pages", and a site entry with a url, or a backend entry with
// serves_pages, may have "browser_roles" (checkQABrowserRoles). A backend
// entry may have "companion", and a companion must have "deployment"
// (checkQADeployment); a site entry with a url may have
// "backends_not_deployed" (checkQABackendsNotDeployed).
func parseQAPreviews(raw string) ([]QAPreview, error) {
	var elements []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &elements); err != nil {
		return nil, fmt.Errorf("QA_PREVIEWS must be a JSON array of preview entries: %v", err)
	}
	type key struct{ repository, kind string }
	seen := map[key]bool{}
	backends := map[string]bool{}
	var previews []QAPreview
	var names []string
	for i, element := range elements {
		// The fields are read as a map first, so an entry can be named in
		// every error and a connection list counts as given even when empty.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(element, &fields); err != nil || fields == nil {
			return nil, fmt.Errorf("QA_PREVIEWS must be a JSON array of preview entries: entry %d is not a JSON object", i+1)
		}
		var repository string
		_ = json.Unmarshal(fields["repository"], &repository)
		name := fmt.Sprintf("QA_PREVIEWS entry %d (%q)", i+1, strings.TrimSpace(repository))
		var e struct {
			Repository          string   `json:"repository"`
			Kind                string   `json:"kind"`
			URL                 string   `json:"url"`
			HealthURL           string   `json:"health_url"`
			Error               string   `json:"error"`
			ConnectedBackends   []string `json:"connected_backends"`
			UnconnectedBackends []string `json:"unconnected_backends"`
			Roles               []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"roles"`
			BrowserRoles []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Backend     string `json:"backend"`
			} `json:"browser_roles"`
			ServesPages         bool                   `json:"serves_pages"`
			Companion           bool                   `json:"companion"`
			Deployment          string                 `json:"deployment"`
			BackendsNotDeployed []QABackendNotDeployed `json:"backends_not_deployed"`
		}
		if err := json.Unmarshal(element, &e); err != nil {
			return nil, fmt.Errorf("%s is not a valid preview entry: %v", name, err)
		}
		p := QAPreview{
			Repository:  strings.TrimSpace(e.Repository),
			Kind:        strings.TrimSpace(e.Kind),
			URL:         strings.TrimSpace(e.URL),
			HealthURL:   strings.TrimSpace(e.HealthURL),
			Error:       strings.TrimSpace(e.Error),
			ServesPages: e.ServesPages,
		}
		p.ConnectedBackends = trimmedUnique(e.ConnectedBackends)
		p.UnconnectedBackends = trimmedUnique(e.UnconnectedBackends)
		if p.Repository == "" || !filepath.IsLocal(p.Repository) {
			return nil, fmt.Errorf("%s must name a repository directory inside /work", name)
		}
		if p.Kind != QAPreviewSite && p.Kind != QAPreviewBackend {
			return nil, fmt.Errorf("%s has kind %q: must be %q or %q", name, p.Kind, QAPreviewSite, QAPreviewBackend)
		}
		if seen[key{p.Repository, p.Kind}] {
			return nil, fmt.Errorf("%s repeats the %s preview of repository %q", name, p.Kind, p.Repository)
		}
		seen[key{p.Repository, p.Kind}] = true
		_, hasConnected := fields["connected_backends"]
		_, hasUnconnected := fields["unconnected_backends"]
		lists := hasConnected || hasUnconnected
		deployed := p.URL != "" || p.HealthURL != ""
		switch {
		case deployed && p.Error != "":
			return nil, fmt.Errorf("%s must have either url or error, not both", name)
		case p.Error != "":
			if lists {
				return nil, fmt.Errorf("%s failed to deploy, so it must not have connected_backends or unconnected_backends", name)
			}
		case !deployed:
			return nil, fmt.Errorf("%s must have url or error", name)
		default:
			if problem := qaURLProblem(p.URL); problem != "" {
				return nil, fmt.Errorf("%s: the url %s", name, problem)
			}
			if p.Kind == QAPreviewSite && p.HealthURL != "" {
				return nil, fmt.Errorf("%s is a site, so it must not have a health_url", name)
			}
			if p.Kind == QAPreviewBackend {
				if problem := qaURLProblem(p.HealthURL); problem != "" {
					return nil, fmt.Errorf("%s: the health_url %s", name, problem)
				}
			}
		}
		if p.Kind == QAPreviewBackend {
			if lists {
				return nil, fmt.Errorf("%s is a backend, so it must not have connected_backends or unconnected_backends", name)
			}
			backends[p.Repository] = true
		}
		if _, hasRoles := fields["roles"]; hasRoles {
			switch {
			case p.Error != "":
				return nil, fmt.Errorf("%s failed to deploy, so it must not have roles", name)
			case p.Kind != QAPreviewBackend:
				return nil, fmt.Errorf("%s is a site, so it must not have roles", name)
			}
			for _, r := range e.Roles {
				p.Roles = append(p.Roles, QARole{Name: r.Name, Description: r.Description})
			}
			if err := checkQARoles(name, p.Roles); err != nil {
				return nil, err
			}
		}
		if _, hasServesPages := fields["serves_pages"]; hasServesPages {
			switch {
			case p.Error != "":
				return nil, fmt.Errorf("%s failed to deploy, so it must not have serves_pages", name)
			case p.Kind != QAPreviewBackend:
				return nil, fmt.Errorf("%s is a site, so it must not have serves_pages", name)
			}
		}
		if _, hasBrowserRoles := fields["browser_roles"]; hasBrowserRoles {
			switch {
			case p.Error != "":
				return nil, fmt.Errorf("%s failed to deploy, so it must not have browser_roles", name)
			case p.Kind == QAPreviewBackend && !p.ServesPages:
				return nil, fmt.Errorf("%s is a backend, so it must not have browser_roles", name)
			}
			for _, r := range e.BrowserRoles {
				p.BrowserRoles = append(p.BrowserRoles, QABrowserRole{Name: r.Name, Description: r.Description, Backend: strings.TrimSpace(r.Backend)})
			}
			if err := checkQABrowserRoles(name, p); err != nil {
				return nil, err
			}
		}
		// encoding/json reads null as false, "" or an empty list, so the new
		// fields reject it here, before their own checks.
		for _, field := range []string{"companion", "deployment", "backends_not_deployed"} {
			if v, ok := fields[field]; ok && string(bytes.TrimSpace(v)) == "null" {
				return nil, fmt.Errorf("%s has %s null: it must be a value of its type", name, field)
			}
		}
		if _, hasCompanion := fields["companion"]; hasCompanion {
			if p.Kind != QAPreviewBackend {
				return nil, fmt.Errorf("%s is a site, so it must not have companion", name)
			}
			p.Companion = e.Companion
		}
		_, hasDeployment := fields["deployment"]
		switch {
		case p.Companion:
			p.Deployment = strings.TrimSpace(e.Deployment)
			if err := checkQADeployment(name, p.Deployment); err != nil {
				return nil, err
			}
		case hasDeployment:
			return nil, fmt.Errorf("%s is not a companion, so it must not have deployment", name)
		}
		if _, hasNotDeployed := fields["backends_not_deployed"]; hasNotDeployed {
			switch {
			case p.Kind != QAPreviewSite:
				return nil, fmt.Errorf("%s is a backend, so it must not have backends_not_deployed", name)
			case p.Error != "":
				return nil, fmt.Errorf("%s failed to deploy, so it must not have backends_not_deployed", name)
			}
			for _, item := range e.BackendsNotDeployed {
				p.BackendsNotDeployed = append(p.BackendsNotDeployed, QABackendNotDeployed{
					Variable: strings.TrimSpace(item.Variable),
					API:      strings.TrimSpace(item.API),
					Reason:   strings.TrimSpace(item.Reason),
				})
			}
			if err := checkQABackendsNotDeployed(name, p.BackendsNotDeployed); err != nil {
				return nil, err
			}
		}
		previews = append(previews, p)
		names = append(names, name)
	}
	// The lists name backend entries anywhere in the array, so they are
	// checked once every entry is known.
	for i, p := range previews {
		listed := map[string]string{}
		for _, list := range []struct {
			field string
			repos []string
		}{{"connected_backends", p.ConnectedBackends}, {"unconnected_backends", p.UnconnectedBackends}} {
			for _, repo := range list.repos {
				if !backends[repo] {
					return nil, fmt.Errorf("%s: %s names %q, which has no backend entry in QA_PREVIEWS", names[i], list.field, repo)
				}
				if field, dup := listed[repo]; dup && field != list.field {
					return nil, fmt.Errorf("%s names backend %q in both connected_backends and unconnected_backends", names[i], repo)
				}
				listed[repo] = list.field
			}
		}
	}
	return previews, nil
}

// checkQADeployment checks a companion backend entry's deployment, trimmed:
// not empty, at most maxQADeploymentLength characters and no control
// characters. name names the entry in the error.
func checkQADeployment(name, deployment string) error {
	if deployment == "" {
		return fmt.Errorf("%s is a companion, so it must have a deployment", name)
	}
	if n := utf8.RuneCountInString(deployment); n > maxQADeploymentLength {
		return fmt.Errorf("%s has a deployment of %d characters: at most %d", name, n, maxQADeploymentLength)
	}
	if hasControl(deployment) {
		return fmt.Errorf("%s has a deployment with a control character", name)
	}
	return nil
}

// checkQABackendsNotDeployed checks a site entry's backends_not_deployed,
// each item trimmed: at most maxQABackendsNotDeployed, each with a variable
// no other has, of at most maxQANotDeployedVariableLength characters and no
// whitespace or control characters; an api (may be empty) of at most
// maxQANotDeployedAPILength characters; and a reason of at most
// maxQANotDeployedReasonLength characters, neither with control characters.
// name names the entry in the error.
func checkQABackendsNotDeployed(name string, items []QABackendNotDeployed) error {
	if len(items) > maxQABackendsNotDeployed {
		return fmt.Errorf("%s has %d backends_not_deployed: at most %d", name, len(items), maxQABackendsNotDeployed)
	}
	seen := map[string]bool{}
	for i, item := range items {
		what := fmt.Sprintf("%s: backends_not_deployed item %d", name, i+1)
		switch {
		case item.Variable == "":
			return fmt.Errorf("%s has no variable", what)
		case utf8.RuneCountInString(item.Variable) > maxQANotDeployedVariableLength:
			return fmt.Errorf("%s has a variable of %d characters: at most %d", what, utf8.RuneCountInString(item.Variable), maxQANotDeployedVariableLength)
		case strings.IndexFunc(item.Variable, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0:
			return fmt.Errorf("%s has variable %q: it must have no whitespace or control characters", what, item.Variable)
		case seen[item.Variable]:
			return fmt.Errorf("%s repeats variable %q in backends_not_deployed", name, item.Variable)
		}
		seen[item.Variable] = true
		switch {
		case utf8.RuneCountInString(item.API) > maxQANotDeployedAPILength:
			return fmt.Errorf("%s has an api of %d characters: at most %d", what, utf8.RuneCountInString(item.API), maxQANotDeployedAPILength)
		case hasControl(item.API):
			return fmt.Errorf("%s has an api with a control character", what)
		case item.Reason == "":
			return fmt.Errorf("%s has no reason", what)
		case utf8.RuneCountInString(item.Reason) > maxQANotDeployedReasonLength:
			return fmt.Errorf("%s has a reason of %d characters: at most %d", what, utf8.RuneCountInString(item.Reason), maxQANotDeployedReasonLength)
		case hasControl(item.Reason):
			return fmt.Errorf("%s has a reason with a control character", what)
		}
	}
	return nil
}

// hasControl says s has a control character.
func hasControl(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

// checkQARoles checks a backend entry's roles: at most maxQARoles, each with a
// name matching qaRoleName that no other has, and a description of at most
// maxQARoleDescriptionLength characters. name names the entry in the error.
func checkQARoles(name string, roles []QARole) error {
	if len(roles) > maxQARoles {
		return fmt.Errorf("%s has %d roles: at most %d", name, len(roles), maxQARoles)
	}
	seen := map[string]bool{}
	for i, r := range roles {
		if !qaRoleName.MatchString(r.Name) {
			return fmt.Errorf("%s: role %d has name %q: must match %s", name, i+1, r.Name, qaRoleName)
		}
		if seen[r.Name] {
			return fmt.Errorf("%s repeats role %q", name, r.Name)
		}
		seen[r.Name] = true
		if n := utf8.RuneCountInString(r.Description); n > maxQARoleDescriptionLength {
			return fmt.Errorf("%s: role %q has a description of %d characters: at most %d", name, r.Name, n, maxQARoleDescriptionLength)
		}
	}
	return nil
}

// checkQABrowserRoles checks entry p's browser roles: each of a backend in a
// site's connected_backends, or of a backend entry itself, with a name
// matching qaRoleName, a description of at most maxQARoleDescriptionLength
// characters, no (backend, name) twice and at most maxQARoles per backend.
// name names the entry in the error.
func checkQABrowserRoles(name string, p QAPreview) error {
	roles, connected, list := p.BrowserRoles, p.ConnectedBackends, "is not in its connected_backends"
	if p.Kind == QAPreviewBackend {
		connected, list = []string{p.Repository}, "is not its own repository"
	}
	perBackend := map[string]int{}
	for _, r := range roles {
		perBackend[r.Backend]++
	}
	for _, backend := range connected {
		if n := perBackend[backend]; n > maxQARoles {
			return fmt.Errorf("%s has %d browser roles of backend %q: at most %d", name, n, backend, maxQARoles)
		}
	}
	type key struct{ backend, name string }
	seen := map[key]bool{}
	for i, r := range roles {
		if !slices.Contains(connected, r.Backend) {
			return fmt.Errorf("%s: browser role %d has backend %q, which %s", name, i+1, r.Backend, list)
		}
		if !qaRoleName.MatchString(r.Name) {
			return fmt.Errorf("%s: browser role %d has name %q: must match %s", name, i+1, r.Name, qaRoleName)
		}
		if seen[key{r.Backend, r.Name}] {
			return fmt.Errorf("%s repeats browser role %q of backend %q", name, r.Name, r.Backend)
		}
		seen[key{r.Backend, r.Name}] = true
		if n := utf8.RuneCountInString(r.Description); n > maxQARoleDescriptionLength {
			return fmt.Errorf("%s: browser role %q has a description of %d characters: at most %d", name, r.Name, n, maxQARoleDescriptionLength)
		}
	}
	return nil
}

// trimmedUnique returns repos trimmed, each once, in their first order; nil
// when there are none.
func trimmedUnique(repos []string) []string {
	var out []string
	for _, repo := range repos {
		repo = strings.TrimSpace(repo)
		if !slices.Contains(out, repo) {
			out = append(out, repo)
		}
	}
	return out
}

// qaURLProblem says what is wrong with a URL a QA run is handed to open, or
// "": it must be https, carry no user info and use port 443 (or none).
func qaURLProblem(rawURL string) string {
	if rawURL == "" {
		return "is missing"
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Sprintf("is invalid: %v", err)
	}
	if u.Scheme != "https" || u.Opaque != "" || u.Hostname() == "" {
		return "must be an https URL"
	}
	if u.User != nil {
		return "must not carry user info"
	}
	if port := u.Port(); port != "" && port != "443" {
		return "must use port 443 or none"
	}
	return ""
}

// parseQAURLs reads QA_URLS: comma-separated "<repository>=<url>" entries,
// exactly one for every repository and none for anything else. Each URL must
// be https, carry no user info and use port 443 (or none): a production QA
// run only ever opens the deployment's own public site, and a URL that is
// anything else is the runner handing over the wrong thing.
func parseQAURLs(raw string, repos []string) (map[string]string, error) {
	want := map[string]bool{}
	for _, repo := range repos {
		want[repo] = true
	}
	urls := map[string]string{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		repo, rawURL, ok := strings.Cut(entry, "=")
		repo, rawURL = strings.TrimSpace(repo), strings.TrimSpace(rawURL)
		if !ok || repo == "" || rawURL == "" {
			return nil, fmt.Errorf("QA_URLS entry %q must be <repository>=<url>", entry)
		}
		if !want[repo] {
			return nil, fmt.Errorf("QA_URLS entry %q names a repository that is not in QA_REPOSITORIES", entry)
		}
		if _, dup := urls[repo]; dup {
			return nil, fmt.Errorf("QA_URLS entry %q repeats repository %q", entry, repo)
		}
		if problem := qaURLProblem(rawURL); problem != "" {
			return nil, fmt.Errorf("QA_URLS entry %q: the url %s", entry, problem)
		}
		urls[repo] = rawURL
	}
	for _, repo := range repos {
		if _, ok := urls[repo]; !ok {
			return nil, fmt.Errorf("QA_URLS has no entry for repository %q (required when QA_TARGET is %s)", repo, QATargetProduction)
		}
	}
	return urls, nil
}

// ReviewEffortLevels are the REVIEW_EFFORT values agentbox accepts, in
// increasing order of effort. They are Claude Code's --effort levels; the
// codex and opencode drivers pass the same word through to their own flag.
var ReviewEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}

// parseReviewEffort reads REVIEW_EFFORT: trimmed, lowercased, and accepted only
// when it is one of ReviewEffortLevels. Anything else non-empty is dropped with
// a warning on stderr, and the run uses the model's default effort.
//
// Validated here rather than left to the agent CLI because Codex does not
// validate model_reasoning_effort at all: an unknown value is sent to the API,
// which rejects it and fails the run.
func parseReviewEffort(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return ""
	}
	for _, level := range ReviewEffortLevels {
		if v == level {
			return v
		}
	}
	fmt.Fprintf(os.Stderr, "warning: REVIEW_EFFORT=%s is not one of %s; using the model's default effort\n",
		v, strings.Join(ReviewEffortLevels, ", "))
	return ""
}

// parseReviewFixDiffs reads the JSON object in REVIEW_FIX_DIFFS: repository
// directory → path of the last fix run's diff file inside the container.
//
// Every failure is ignored with a warning rather than failing the load: the
// fix diff only tells the reviewer where to START, and a round without it
// reviews the whole change exactly as a round always has. An entry is dropped
// when its directory is not a local path, its path is not under workDir, or
// the path is not a readable regular file — the prompt must never point the
// reviewer at a file that is not there, or at one outside the workspace.
func parseReviewFixDiffs(raw, workDir string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		fmt.Fprintf(os.Stderr, "warning: ignoring malformed REVIEW_FIX_DIFFS: %v\n", err)
		return nil
	}
	out := map[string]string{}
	for dir, path := range parsed {
		dir = strings.TrimSpace(dir)
		if dir == "" || !filepath.IsLocal(dir) {
			fmt.Fprintf(os.Stderr, "warning: ignoring REVIEW_FIX_DIFFS entry %q: not a repository directory inside WORK_DIR\n", dir)
			continue
		}
		if !pathUnder(path, workDir) {
			fmt.Fprintf(os.Stderr, "warning: ignoring REVIEW_FIX_DIFFS entry %q: %q is not under WORK_DIR\n", dir, path)
			continue
		}
		if err := readableFile(path); err != nil {
			fmt.Fprintf(os.Stderr, "warning: ignoring REVIEW_FIX_DIFFS entry %q: %v\n", dir, err)
			continue
		}
		out[dir] = filepath.Clean(path)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseReviewRunBaseCommits reads the JSON object in REVIEW_RUN_BASE_COMMITS:
// repository directory → the commit this run started from, for exactly the
// repositories in baseCommits.
//
// Every failure ignores the WHOLE variable with a warning rather than failing
// the load: it only tells the reviewer where to start, and a review without it
// reviews the whole change as always. A repository in baseCommits with no
// (or a blank) commit here voids it too — a partial map would say the missing
// repositories did not change in this run. Keys not in baseCommits are dropped.
func parseReviewRunBaseCommits(raw string, baseCommits map[string]string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		fmt.Fprintf(os.Stderr, "warning: ignoring malformed REVIEW_RUN_BASE_COMMITS: %v\n", err)
		return nil
	}
	out := make(map[string]string, len(baseCommits))
	for dir := range baseCommits {
		sha := strings.TrimSpace(parsed[dir])
		if sha == "" {
			fmt.Fprintf(os.Stderr, "warning: ignoring REVIEW_RUN_BASE_COMMITS: it has no commit for repository %q\n", dir)
			return nil
		}
		out[dir] = sha
	}
	return out
}

// pathUnder reports whether path is an absolute path strictly inside root,
// judged lexically after cleaning both.
func pathUnder(path, root string) bool {
	if !filepath.IsAbs(path) || root == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

// readableFile reports why path is not a regular file that can be opened for
// reading, or nil when it is one.
//
// The type is checked before the open: opening a FIFO with no writer blocks,
// and an unusable optional entry must be dropped, not stall the review. The
// open is also non-blocking, and the descriptor is checked again, in case the
// path is replaced between the two.
func readableFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	return nil
}

// parseReviewOpenFindings reads the JSON array in REVIEW_OPEN_FINDINGS.
//
// Absent or empty is no findings — the shape of round 1. Anything present but
// unparseable is an error: a runner that sent a list meant the review to see
// it, and a review that silently dropped it would re-report or re-rate the
// same problems as if it had never seen them.
//
// An entry with no key is dropped: the key is how the runner matches the
// status back to the finding it asked about, and a status it cannot match is
// indistinguishable from one that never arrived.
func parseReviewOpenFindings(raw string) ([]ReviewOpenFinding, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var parsed []ReviewOpenFinding
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, fmt.Errorf("invalid REVIEW_OPEN_FINDINGS: %w", err)
	}
	out := make([]ReviewOpenFinding, 0, len(parsed))
	for _, f := range parsed {
		if strings.TrimSpace(f.Key) == "" {
			continue
		}
		f.Key = strings.TrimSpace(f.Key)
		out = append(out, f)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// parseReviewPasses splits the comma-separated pass list, dropping empties,
// duplicates and names this release cannot run, while preserving order.
//
// An unknown name is DROPPED WITH A WARNING rather than accepted. Carried
// through, it would reach the prompt as a pass the agent is asked to run and
// the trailer instruction as a parameter it may report against — producing
// findings under a parameter no consumer can map, which the runner then
// annotates rather than acts on. The warning is what makes a newer runner
// talking to an older image visible instead of merely quiet.
//
// An empty list — whether unset or emptied by the filter — is the default set
// rather than "no passes": a review asked to run with no passes at all would
// report nothing and look clean.
func parseReviewPasses(raw string) []string {
	seen := map[string]bool{}
	var out []string
	var dropped []string
	for _, p := range strings.Split(raw, ",") {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		if !knownReviewPasses[p] {
			dropped = append(dropped, p)
			continue
		}
		out = append(out, p)
	}
	if len(dropped) > 0 {
		fmt.Fprintf(os.Stderr, "[agentbox] review: ignoring unknown REVIEW_PASSES %s; this image can run %s\n",
			strings.Join(dropped, ", "), strings.Join(sortedKnownReviewPasses(), ", "))
	}
	if len(out) == 0 {
		return append([]string{}, defaultReviewPasses...)
	}
	return out
}

// agentVersionForType reads the env var that holds the pinned version
// for the given agent. Unknown types return "" (the Driver lookup
// will reject them later with a clearer error).
func agentVersionForType(agentType string) string {
	switch agentType {
	case "claude-code":
		return os.Getenv("CLAUDE_CODE_VERSION")
	case "codex":
		return os.Getenv("CODEX_VERSION")
	case "opencode":
		return os.Getenv("OPENCODE_VERSION")
	}
	return ""
}

// parseNoActivityTimeout returns the default for "", zero for "0", or
// a parsed Go duration. Negatives and non-durations are errors.
func parseNoActivityTimeout(v string) (time.Duration, error) {
	if v == "" {
		return defaultNoActivityTimeout, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid NO_ACTIVITY_TIMEOUT %q: %w", v, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("NO_ACTIVITY_TIMEOUT must be non-negative, got %s", d)
	}
	return d, nil
}

// loadCredentials validates that the credentials the chosen agent needs
// are present, failing fast at startup. The agent CLI itself reads its key
// from the inherited process env (buildEnv forwards os.Environ); this is a
// presence check, not a hand-off.
func (c *Config) loadCredentials() error {
	switch c.AgentType {
	case "codex":
		return c.loadCodexCredentials()
	case "opencode":
		return c.loadOpencodeCredentials()
	}
	return c.loadClaudeCredentials()
}

// loadCodexCredentials requires OPENAI_API_KEY — the key the Codex CLI
// actually authenticates with; without it codex falls back to interactive
// ChatGPT login (blocked by the proxy) and 401s on api.openai.com.
// CODEX_API_KEY — the original contract name, which nothing reads — is
// accepted as a legacy alias and mapped onto OPENAI_API_KEY when only it is
// set, so control planes that predate the rename keep authenticating.
// OpenAI direct only in v1 (no provider dispatch).
func (c *Config) loadCodexCredentials() error {
	if strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) != "" {
		return nil
	}
	if legacy := strings.TrimSpace(os.Getenv("CODEX_API_KEY")); legacy != "" {
		if err := os.Setenv("OPENAI_API_KEY", legacy); err != nil {
			return fmt.Errorf("error mapping CODEX_API_KEY to OPENAI_API_KEY: %w", err)
		}
		return nil
	}
	return fmt.Errorf("OPENAI_API_KEY is required for codex (CODEX_API_KEY is accepted as a legacy alias)")
}

// loadOpencodeCredentials validates the API key for the provider implied by the
// selected model. opencode is multi-provider: the model is a "provider/model"
// id (e.g. "anthropic/claude-sonnet-4-6"), so the key it needs depends on the
// provider prefix. For a known provider the matching key must be present
// (fail-fast, mirroring the codex/claude checks). For an unknown or prefix-less
// model this is lenient — opencode autodetects whatever provider key is in the
// env and 401s at runtime if none matches (the parser flags the auth failure →
// exit 2). The agent CLI reads the key from the inherited env; this is a
// presence check, not a hand-off.
func (c *Config) loadOpencodeCredentials() error {
	provider, _, _ := strings.Cut(c.Model, "/")
	envKey := opencodeProviderEnvKey(provider)
	if envKey == "" {
		return nil
	}
	if strings.TrimSpace(os.Getenv(envKey)) == "" {
		return fmt.Errorf("%s is required for opencode model %q", envKey, c.Model)
	}
	return nil
}

// opencodeProviderEnvKey maps an opencode provider id to the env var holding its
// API key, for the common providers. Returns "" for providers not in the table
// (the lenient path). The names follow opencode's provider conventions and
// should be confirmed per provider; GEMINI_API_KEY in particular has also been
// GOOGLE_GENERATIVE_AI_API_KEY historically. Kept roughly aligned with
// providerHostFromModel in internal/opencode (deliberately not shared — config
// is imported by drivers, so importing the driver here would cycle).
func opencodeProviderEnvKey(provider string) string {
	switch provider {
	case "anthropic":
		return "ANTHROPIC_API_KEY"
	case "openai":
		return "OPENAI_API_KEY"
	case "openrouter":
		return "OPENROUTER_API_KEY"
	// Keyed on opencode's provider id ("novita-ai"), not our catalogue key
	// ("novita"). Must stay in step with providerHostFromModel in
	// internal/opencode — the two tables are deliberately not shared to avoid
	// an import cycle, so a provider added to one and not the other either
	// fails the credential check or gets its egress denied.
	case "novita-ai":
		return "NOVITA_API_KEY"
	case "google":
		return "GEMINI_API_KEY"
	case "groq":
		return "GROQ_API_KEY"
	case "xai":
		return "XAI_API_KEY"
	case "deepseek":
		return "DEEPSEEK_API_KEY"
	case "mistral":
		return "MISTRAL_API_KEY"
	}
	return ""
}

// loadClaudeCredentials validates the Anthropic Direct, subscription OAuth, or
// Bedrock path (exactly one must be set). Like the other loaders this is a
// presence check — the agent CLI reads the actual credential from the
// inherited env; agentbox just fails fast when none (or more than one) is set.
func (c *Config) loadClaudeCredentials() error {
	anthropicKey := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))
	oauthToken := strings.TrimSpace(os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"))
	bedrockFlag := os.Getenv("CLAUDE_CODE_USE_BEDROCK") == "1"

	set := 0
	if anthropicKey != "" {
		set++
	}
	if oauthToken != "" {
		set++
	}
	if bedrockFlag {
		set++
	}
	if set > 1 {
		return fmt.Errorf("multiple Claude credential paths set; specify exactly one of ANTHROPIC_API_KEY, CLAUDE_CODE_OAUTH_TOKEN, or CLAUDE_CODE_USE_BEDROCK=1")
	}

	if anthropicKey != "" {
		c.AnthropicDirect = &AnthropicDirectCreds{APIKey: anthropicKey}
		return nil
	}

	if oauthToken != "" {
		c.Subscription = &SubscriptionCreds{OAuthToken: oauthToken}
		return nil
	}

	if bedrockFlag {
		creds := &BedrockCreds{
			AccessKeyID:     os.Getenv("AWS_ACCESS_KEY_ID"),
			SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
			SessionToken:    os.Getenv("AWS_SESSION_TOKEN"),
			Region:          os.Getenv("AWS_REGION"),
		}
		if creds.AccessKeyID == "" || creds.SecretAccessKey == "" || creds.Region == "" {
			return fmt.Errorf("CLAUDE_CODE_USE_BEDROCK=1 requires AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, and AWS_REGION")
		}
		c.Bedrock = creds
		return nil
	}

	return fmt.Errorf("no credentials provided: set ANTHROPIC_API_KEY, CLAUDE_CODE_OAUTH_TOKEN, or CLAUDE_CODE_USE_BEDROCK=1 plus AWS credentials")
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// parseBoolEnv reports whether the named env var holds a truthy value
// ("1", "true", or "yes", case-insensitive). Anything else, including
// unset, is false.
func parseBoolEnv(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// parsePositiveIntEnv returns the named env var as a positive integer, or 0
// when it is unset, not an integer, or not positive.
func parsePositiveIntEnv(key string) int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key)))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// parseStrictBoolEnv reports whether the named env var holds "1" or "true"
// (case-insensitive, surrounding space ignored). Anything else — including
// "yes", "0" and unset — is false. Used where a true value drops a safeguard,
// so only the two spellings a runner is contracted to send count.
func parseStrictBoolEnv(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true":
		return true
	}
	return false
}

// loadAppendSystemPrompt reads the file named by APPEND_SYSTEM_PROMPT_FILE
// and returns its contents, to be passed inline via the agent's
// --append-system-prompt flag (the CLI has no --append-system-prompt-file
// variant). Returns "" when the env var is unset; errors when it is set
// but the file cannot be read.
func loadAppendSystemPrompt() (string, error) {
	path := strings.TrimSpace(os.Getenv("APPEND_SYSTEM_PROMPT_FILE"))
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("APPEND_SYSTEM_PROMPT_FILE %q is not readable: %w", path, err)
	}
	return string(b), nil
}
