package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/deployment-io/agentbox/internal/cgroupmem"
	"github.com/deployment-io/agentbox/internal/config"
	"github.com/deployment-io/agentbox/internal/progress"
	"github.com/deployment-io/agentbox/internal/qa"
	"github.com/deployment-io/agentbox/internal/result"
	"github.com/deployment-io/agentbox/internal/review"
	"github.com/deployment-io/agentbox/internal/verify"
)

// parserProgressSource adapts an OutputParser into a progress.Source.
// Returns the parser's current State as a flat Snapshot. Called by the
// progress writer's loop on its own cadence (independent of agent
// output rate).
type parserProgressSource struct{ p OutputParser }

func (s parserProgressSource) Snapshot() progress.Snapshot {
	st := s.p.State()
	return progress.Snapshot{
		Turns:           st.Turns,
		InputTokens:     st.TokenUsage.InputTokens,
		OutputTokens:    st.TokenUsage.OutputTokens,
		CacheReadTokens: st.TokenUsage.CacheReadTokens,
	}
}

// shutdownGrace is the SIGTERM → SIGKILL wait.
const shutdownGrace = 10 * time.Second

type cancelReason int

const (
	reasonSignal cancelReason = iota
	reasonTimeout
	reasonLimit
)

// Run spawns the agent subprocess via the Driver, streams its output
// through the Driver's OutputParser, and returns an Outcome (success,
// failure, cancelled, or timeout). On cancellation or no-activity
// timeout, forwards SIGTERM with grace before SIGKILL.
//
// The returned Outcome carries metadata about what actually ran —
// AgentType (from cfg), AgentVersion (from Driver.DetectVersion),
// Model (last value the parser observed in the agent's output stream,
// when exposed), and StartedAt/EndedAt unix-second timestamps around
// the subprocess. These are populated via a single deferred snapshot
// regardless of which return path fires so the result file is
// self-describing for any exit type.
func Run(ctx context.Context, cfg *config.Config, driver Driver) (outcome result.Outcome) {
	agentVersion := driver.DetectVersion()

	if cfg.Mode == config.ModeReview {
		logReviewEffort(cfg, os.Stderr)
		// Stamped on every return path, including the skipped and failed
		// outcomes that never reach the agent, so the result file always says
		// which effort the round was configured for.
		defer func() {
			effort := cfg.ReviewEffort
			outcome.ReviewEffort = &effort
		}()
	}

	// Review mode's work item is the diff, not a prompt someone handed us: it
	// is computed here, before anything else, because the cost gate can decide
	// that no pass is worth running and that answer needs no agent at all.
	var reviewPlan review.Plan
	if cfg.Mode == config.ModeReview {
		verifyReadOnlyMounts(cfg, os.Stderr)
		cfg.ReviewCanRunCommands = cfg.ReviewReadOnlyMounts && driver.Capabilities().ReviewCommands
		plan, err := review.Build(cfg)
		if err != nil {
			// The diff could not be computed, so nothing was examined. This
			// must FAIL rather than come back with an empty findings list,
			// which the consumer would read as a clean review.
			return failedReviewOutcome(cfg, agentVersion, err)
		}
		reviewPlan = plan
		// The diff files are this round's input and nobody else's: a fix
		// run that followed would otherwise find last round's change on
		// disk, and the next round rewrites them anyway.
		defer review.Cleanup(cfg.WorkDir)
		if reviewPlan.NothingToReview() {
			return skippedReviewOutcome(cfg, agentVersion, reviewPlan)
		}
		cfg.StepPrompt = reviewPlan.Prompt
		// Narrow the config to the passes the cost gate actually left
		// standing, BEFORE BuildArgs reads it. The drivers derive the
		// trailer instruction's parameter list from cfg.ReviewPasses, so
		// without this a gated-out pass is still named as one the agent may
		// report against — inviting findings for a pass that never ran.
		cfg.ReviewPasses = reviewPlan.Passes
	} else if cfg.Mode == config.ModeQA {
		// QA is blind: its prompt is the criteria, the repository names and
		// the rules. No diff, no repository, nothing an implement run wrote.
		cfg.StepPrompt = qa.Build(cfg)
	} else {
		// Steer the agent to write inside the checked-out repo subdirs rather
		// than the /work root (its cwd). Agent-agnostic; every batch driver
		// folds cfg.StepPrompt into its args. No-op when there are no
		// repositories — and meaningless for a review, which writes nothing.
		cfg.StepPrompt = anchorPromptToRepos(cfg.StepPrompt, cfg.WorkDir)
	}

	// Snapshot each repository's commit BEFORE the agent can move it. This is
	// the baseline a failed verify is replayed against — see
	// recordStartCommits for why HEAD at the end of the run is not one.
	// A QA run has no repositories in its work dir and replays no verify.
	var startCommits map[string]string
	if cfg.Mode != config.ModeQA {
		startCommits = recordStartCommits(cfg.WorkDir)
	}

	cmd := exec.Command(driver.Binary(), driver.BuildArgs(cfg)...)
	cmd.Dir = cfg.WorkDir
	cmd.Env = buildEnv()
	if in := driver.Stdin(cfg); in != "" {
		cmd.Stdin = strings.NewReader(in)
	}

	parser := driver.NewOutputParser()
	pr, pw := io.Pipe()
	tracker := newActivityTracker()

	// Phase 5.5b: live progress snapshots into <result-dir>/progress.json.
	// The runner polls the file on its existing 5s heartbeat cadence and
	// forwards the snapshot to the server, where the dashboard surfaces
	// it as live turn / token counters. Stop is deferred so the final
	// flush happens before Run returns — without it, the heartbeat
	// following Run completion would see a snapshot up to WriteInterval
	// stale (or worse, the file might not exist yet for a fast run).
	progressWriter := progress.NewWriter(filepath.Dir(result.Path()), parserProgressSource{p: parser})
	progressWriter.Start()
	defer progressWriter.Stop()

	// Replace os.Stdout in the MultiWriter with a Driver-supplied
	// formatter that turns the agent's native output (e.g., Claude
	// Code's stream-json) into compact one-line summaries before the
	// bytes reach the container's stdout. The parser pipe (pw) still
	// sees the raw stream for structured capture; nothing about
	// result.json or progress.json changes.
	humanOut := driver.NewLogFormatter(os.Stdout)
	defer humanOut.Close()

	cmd.Stdout = io.MultiWriter(humanOut, pw, tracker)

	stderrBuf := &bytes.Buffer{}
	cmd.Stderr = io.MultiWriter(os.Stderr, stderrBuf, tracker)

	parseDone := make(chan struct{})
	go func() {
		defer close(parseDone)
		parser.Consume(pr)
	}()

	// startedAt is captured immediately before cmd.Start so the value
	// reflects when agentbox actually launched the subprocess; endedAt
	// is captured the moment cmd.Wait returns (or, on a Start failure,
	// right after the failed Start). All return paths through this
	// function ensure parseDone has closed before the deferred snapshot
	// reads parser.State(), so the model lookup races neither Consume
	// nor a torn read.
	var startedAt, endedAt int64
	defer func() {
		st := parser.State()
		outcome.AgentType = cfg.AgentType
		outcome.AgentVersion = agentVersion
		outcome.StartedAt = startedAt
		outcome.EndedAt = endedAt
		outcome.Model = st.Model
		outcome.CostUSD = st.CostUSD
	}()

	startedAt = time.Now().Unix()
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		<-parseDone
		endedAt = time.Now().Unix()
		oc := result.Outcome{
			Status:   result.StatusFailure,
			ExitCode: result.ExitExecutionFailure,
			Error:    fmt.Sprintf("failed to start %s: %v", driver.Binary(), err),
		}
		if cfg.Mode == config.ModeReview {
			liftReview(&oc, reviewPlan)
		}
		if cfg.Mode == config.ModeQA {
			liftQA(&oc, cfg)
		}
		return oc
	}

	watcherCtx, stopWatcher := context.WithCancel(ctx)
	defer stopWatcher()
	timeoutReached := make(chan struct{}, 1)
	go watchActivity(watcherCtx, tracker, cfg.NoActivityTimeout, timeoutReached)

	// Limit watcher: bounds turns / tokens for agents whose CLI lacks a
	// native cap (Codex). maxTurns reuses MAX_TURNS (the same value passed
	// to claude's --max-turns) as the numeric cap. Agents that report
	// turns/usage only at the end (claude) never trip it mid-run.
	limitReached := make(chan string, 1)
	maxTurnsLimit, _ := strconv.Atoi(cfg.MaxTurns)
	go watchLimits(watcherCtx, parser, maxTurnsLimit, cfg.TokenBudget, limitReached)

	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		// endedAt is written before the channel send; any later read
		// after <-done observes the write (channel-send happens-before
		// channel-receive).
		endedAt = time.Now().Unix()
		_ = pw.Close()
		<-parseDone
		done <- err
	}()

	// Every exit path produces an Outcome here and the review / verify
	// post-processing happens once, below. A shutdown path that returned
	// directly used to skip liftReview entirely, so a review killed by
	// SIGTERM, the no-activity watchdog or the turn cap carried its raw
	// <review> block in changes_summary (and, on the failure paths, inside
	// Error) with no review_result at all.
	var oc result.Outcome
	select {
	case err := <-done:
		// A run that merely ran hot says so here. Without this the first
		// sign of memory pressure is a job dying, with nothing to show it
		// had been climbing for a while. A signal death is left alone —
		// classifyFailure gives it the fuller account, and saying it twice
		// would just be noise.
		if !isSignalKill(err) {
			if mem := cgroupmem.Explain(false); mem != "" {
				fmt.Fprintf(os.Stderr, "[agentbox] %s\n", mem)
			}
		}
		oc = buildOutcome(err, parser.State(), stderrBuf.String(), driver.Binary())
	case <-ctx.Done():
		oc = gracefulShutdown(cmd, done, parser, reasonSignal, "")
	case <-timeoutReached:
		detail := fmt.Sprintf("no agent output for %s; subprocess killed", cfg.NoActivityTimeout)
		fmt.Fprintf(os.Stderr, "[agentbox] %s\n", detail)
		oc = gracefulShutdown(cmd, done, parser, reasonTimeout, detail)
	case msg := <-limitReached:
		detail := msg + "; subprocess killed"
		fmt.Fprintf(os.Stderr, "[agentbox] %s\n", detail)
		oc = gracefulShutdown(cmd, done, parser, reasonLimit, detail)
	}

	if cfg.Mode == config.ModeReview {
		liftReview(&oc, reviewPlan)
		return oc
	}
	if cfg.Mode == config.ModeQA {
		liftQA(&oc, cfg)
		return oc
	}
	annotateVerifyBaseline(ctx, cfg, startCommits, &oc)
	return oc
}

// logReviewEffort names the effort this review run asks its agent for, so the
// Job log shows it for every round whether or not one was set.
func logReviewEffort(cfg *config.Config, w io.Writer) {
	effort := cfg.ReviewEffort
	if effort == "" {
		effort = "model default"
	}
	fmt.Fprintf(w, "[agentbox] review effort: %s\n", effort)
}

// liftReview moves the agent's <review> trailer out of its final message and
// into the outcome, and puts the stripped message back as the changes summary.
//
// Stripping is not optional and is not conditional on the trailer parsing: the
// block is machine payload, and changes_summary is rendered verbatim into a
// pull-request body. A malformed block that leaked there would show a reviewer
// raw JSON where the review's prose should be.
func liftReview(oc *result.Outcome, plan review.Plan) {
	reviewResult, stripped := review.LiftResult(oc.ChangesSummary, plan.Coverage, plan.Open)
	oc.ChangesSummary = stripped
	// Error is built from the agent's own final message on several failure
	// paths (see failureMessage), so it can carry the raw block too. Strip it
	// for the same reason: Error is rendered to a human, and a reader looking
	// for why the round died should not be handed a wall of JSON.
	oc.Error = review.Strip(oc.Error)
	if oc.Status != result.StatusSuccess {
		// The round did not finish, so the planned coverage — which says a
		// pass RAN — is no longer a claim agentbox can stand behind. Report
		// the truth: nothing is known to have been checked.
		reviewResult.Coverage = review.FailedCoverage(
			fmt.Sprintf("the review run ended as %s before it could report coverage", oc.Status))
		// The same goes for its verdicts on the previous round's findings. A
		// "resolved" from a run killed mid-review is not a claim agentbox can
		// stand behind either, and it is the one claim that would clear a
		// must-fix finding — so it is dropped. Absence already means "still
		// present" to the consumer, which is the safe reading of a round that
		// did not finish.
		reviewResult.Previous = nil
		// Nor are deploy requirements from a pass that did not finish.
		reviewResult.DeployRequirements = nil
	}
	oc.ReviewResult = reviewResult
	// A review changes nothing, so the implementer's fields describe work it
	// did not do. Clear them rather than let a stray trailer from a confused
	// agent reach the runner, which merges them into the Step's own record.
	oc.FilesChanged = nil
	oc.VerifyResult = nil
	oc.PRTitle = ""
}

// liftQA moves the agent's <qa> trailer out of its final message and into the
// outcome, stripping every block from the changes summary and the error on
// every path, as liftReview does for <review>.
//
// A run that did not finish is couldnt_run whatever its trailer said: the
// status is the claim that the criteria were checked, and agentbox cannot
// stand behind it for a run that died. What it did report is kept, so a
// reader can see how far it got.
func liftQA(oc *result.Outcome, cfg *config.Config) {
	qaResult, stripped := qa.Lift(cfg, oc.ChangesSummary)
	oc.ChangesSummary = stripped
	oc.Error = qa.Strip(oc.Error)
	if oc.Status != result.StatusSuccess {
		qaResult.Status = result.QAStatusCouldntRun
		reason := fmt.Sprintf("the QA run ended as %s before it finished", oc.Status)
		if oc.Error != "" {
			reason += ": " + oc.Error
		}
		qaResult.StatusReason = truncateQAReason(reason)
	}
	oc.QAResult = qaResult
	// QA changes nothing; clear the implementer's fields as a review does.
	oc.FilesChanged = nil
	oc.VerifyResult = nil
	oc.PRTitle = ""
}

func truncateQAReason(s string) string {
	if r := []rune(s); len(r) > qa.MaxReasonRunes {
		return string(r[:qa.MaxReasonRunes])
	}
	return s
}

// skippedReviewOutcome is the answer when the cost gate stood every pass down:
// a SUCCESSFUL run that examined nothing, with the coverage record saying why.
//
// Success rather than a skip status on purpose — the review did what it was
// asked to do, which was to decide that a documentation-only change does not
// need a security pass. The consumer reads the coverage, not the status, to
// learn what was examined.
func skippedReviewOutcome(cfg *config.Config, agentVersion string, plan review.Plan) result.Outcome {
	now := time.Now().Unix()
	reasons := map[string]bool{}
	// A parameter with no pass, or one nobody asked for, says nothing about
	// why the requested passes stood down.
	for _, c := range plan.Coverage {
		if c.Reason != "" && c.Reason != review.ReasonNoPass && c.Reason != review.ReasonNotRequested {
			reasons[c.Reason] = true
		}
	}
	summary := "No review pass was worth running on this change."
	for reason := range reasons {
		summary = "No review pass was run: " + reason + "."
		break
	}
	fmt.Fprintf(os.Stderr, "[agentbox] review: %s\n", summary)
	return result.Outcome{
		Status:         result.StatusSuccess,
		ExitCode:       result.ExitSuccess,
		AgentType:      cfg.AgentType,
		AgentVersion:   agentVersion,
		StartedAt:      now,
		EndedAt:        now,
		ChangesSummary: summary,
		ReviewResult:   &result.ReviewResult{Findings: []result.ReviewFinding{}, Coverage: plan.Coverage},
	}
}

// failedReviewOutcome is the answer when the diff itself could not be
// computed: a FAILED run whose coverage says, for every parameter, that nothing
// was checked and why.
//
// Failure rather than an empty success on purpose, and the distinction is the
// whole point of the check that produces it. A missing base commit or a
// mis-keyed repository used to yield an empty diff, which the passes then
// reviewed and reported clean — the review equivalent of a test suite that
// passes because it ran no tests. The runner treats a failed round as
// non-fatal, ends the loop and says so in the pull request, which is the
// correct outcome here: no claim is made about work nobody looked at.
func failedReviewOutcome(cfg *config.Config, agentVersion string, err error) result.Outcome {
	now := time.Now().Unix()
	reason := "the review could not compute the diff: " + err.Error()
	fmt.Fprintf(os.Stderr, "[agentbox] review: %s\n", reason)
	return result.Outcome{
		Status:       result.StatusFailure,
		ExitCode:     result.ExitExecutionFailure,
		AgentType:    cfg.AgentType,
		AgentVersion: agentVersion,
		StartedAt:    now,
		EndedAt:      now,
		Error:        reason,
		ReviewResult: &result.ReviewResult{
			Findings: []result.ReviewFinding{},
			Coverage: review.FailedCoverage(reason),
		},
	}
}

// annotateVerifyBaseline replays each failed verification step on the commit
// its repository was checked out at when the run began, so the consumer can
// tell a failure this run introduced from one it inherited. It then reruns
// each passing step on a snapshot of the final code, so the reviewer can be
// told which passes agentbox confirmed.
//
// Only on the SUCCESS path: the runner's verify gate is unreachable when the
// status is anything else, so replaying there would spend minutes producing
// a field nobody reads. The replay honours ctx, so a SIGTERM arriving during
// it aborts promptly instead of extending shutdown by the step timeout.
func annotateVerifyBaseline(ctx context.Context, cfg *config.Config, startCommits map[string]string, oc *result.Outcome) {
	if oc.Status != result.StatusSuccess || oc.VerifyResult == nil {
		return
	}
	opts := verify.Options{
		WorkDir:      cfg.WorkDir,
		StartCommits: startCommits,
		Log:          os.Stderr,
		RunDeadline:  cfg.RunDeadline,
	}
	verify.Annotate(ctx, oc.VerifyResult, opts)
	verify.Recheck(ctx, oc.VerifyResult, opts)
}

// agentboxInputEnv are env vars that form agentbox's OWN input contract
// (read by config.Load into cfg) and are not consumed by the agent CLI —
// the agent receives the prompt via its CLI args, not the environment. They
// are stripped from the agent subprocess env: leaking them is pointless, and
// STEP_PROMPT in particular carries the task description with embedded quotes
// and newlines, which breaks Codex's shell-environment snapshot
// ("Unterminated quoted string"). Credentials (ANTHROPIC_API_KEY /
// OPENAI_API_KEY) and the toolchain/cache vars are NOT here — the agent needs
// those — so they pass through untouched.
var agentboxInputEnv = map[string]bool{
	"STEP_PROMPT":            true,
	"PREVIOUS_STEPS_SUMMARY": true,
	// RUN_DEADLINE bounds agentbox's own verify recheck; the agent has no
	// use for it.
	"RUN_DEADLINE": true,
	// Interactive-mode inputs (read by config.Load; the agent receives the
	// equivalents via CLI args from BuildInteractiveArgs, not the env).
	"AGENT_MODE":                true,
	"SESSION_ID":                true,
	"READ_ONLY":                 true,
	"MAX_BUDGET_USD":            true,
	"APPEND_SYSTEM_PROMPT_FILE": true,
	// Review-mode inputs (read by config.Load; the agent receives the diff,
	// the spec and the pass list folded into the prompt it is given). Stripped
	// for the same reason STEP_PROMPT is: REVIEW_SPEC is free-form prose or
	// JSON with embedded quotes and newlines, and REVIEW_BASE_COMMITS is a
	// JSON object — both break Codex's shell-environment snapshot with
	// "Unterminated quoted string". REVIEW_OPEN_FINDINGS is a JSON array of
	// the same kind of prose and is folded into the prompt the same way.
	"REVIEW_SPEC":            true,
	"REVIEW_PASSES":          true,
	"REVIEW_BASE_COMMITS":    true,
	"REVIEW_ROUND":           true,
	"REVIEW_OPEN_FINDINGS":   true,
	"REVIEW_READONLY_MOUNTS": true,
	"REVIEW_VERIFY_RESULT":   true,
	// REVIEW_FIX_DIFFS is a JSON object of file paths, folded into the
	// prompt as the [What the last fix changed] section.
	"REVIEW_FIX_DIFFS": true,
	// REVIEW_RUN_BASE_COMMITS is a JSON object like REVIEW_BASE_COMMITS,
	// folded into the prompt as the [What this run changed] section.
	"REVIEW_RUN_BASE_COMMITS": true,
	// REVIEW_EFFORT reaches the agent as a CLI flag (see each driver's
	// BuildArgs), not through the environment.
	"REVIEW_EFFORT": true,
	// QA-mode inputs, folded into the QA prompt. QA_SPEC is prose or JSON
	// with embedded quotes and newlines, stripped for the reason STEP_PROMPT
	// is.
	"QA_SPEC":         true,
	"QA_REPOSITORIES": true,
	// QA_TARGET and QA_URLS reach the agent folded into the prompt (the
	// production sites it checks), not through the environment.
	"QA_TARGET": true,
	"QA_URLS":   true,
	// QA_BACKENDS is JSON (the backend previews the runner deployed), folded
	// into the prompt as the [Backend previews] section.
	"QA_BACKENDS": true,
	// QA_PREVIEWS is JSON (every preview the runner deployed), folded into
	// the prompt as the [Previews] section.
	"QA_PREVIEWS": true,
	// QA_API_REQUEST_TOOL is folded into the prompt (the API rule) and the
	// QA tool allowlist.
	"QA_API_REQUEST_TOOL": true,
	// QA_API_SIGN_IN_TOOL is folded into the prompt (the roles and the API
	// rule's sign-in sentence) and the QA tool allowlist.
	"QA_API_SIGN_IN_TOOL": true,
	// QA_EVIDENCE is folded into the QA instruction (the criterion's
	// "evidence" rule).
	"QA_EVIDENCE": true,
}

// agentEnvDenylist are env vars removed from every agent process's
// environment, in every mode, even though agentbox itself does not read them.
//
// CLAUDE_CODE_EFFORT_LEVEL overrides Claude Code's --effort flag. Effort is
// decided by the runner (REVIEW_EFFORT, mapped to --effort by the claude
// driver), not by whatever the container happened to inherit, so a stray
// value must not be allowed to override — or silently set — it.
var agentEnvDenylist = map[string]bool{
	"CLAUDE_CODE_EFFORT_LEVEL": true,
}

// buildEnv forwards the parent env minus agentbox's own input-contract vars
// (already captured into cfg) and agentEnvDenylist. Credential-path dispatch
// is the agent's responsibility; agentbox just forwards the rest. Every agent
// process agentbox starts — batch, review and interactive — gets this env.
func buildEnv() []string {
	parent := os.Environ()
	env := make([]string, 0, len(parent))
	for _, kv := range parent {
		if eq := strings.IndexByte(kv, '='); eq >= 0 && (agentboxInputEnv[kv[:eq]] || agentEnvDenylist[kv[:eq]]) {
			continue
		}
		env = append(env, kv)
	}
	return env
}

func gracefulShutdown(cmd *exec.Cmd, done <-chan error, parser OutputParser, reason cancelReason, detail string) result.Outcome {
	if cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}

	select {
	case <-done:
	case <-time.After(shutdownGrace):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-done
	}

	state := parser.State()
	base := result.Outcome{
		ChangesSummary: state.ChangesSummary,
		FilesChanged:   state.FilesChanged,
		TokenUsage:     state.TokenUsage,
		Turns:          state.Turns,
		PRTitle:        state.PRTitle,
		VerifyResult:   state.VerifyResult,
	}

	switch reason {
	case reasonTimeout:
		base.Status = result.StatusTimeout
		base.ExitCode = result.ExitTimeout
		base.Error = detail
	case reasonLimit:
		// A turn / token cap the agent's CLI didn't self-enforce — treated
		// as a failure (the Step didn't complete within budget), mirroring
		// claude's own error_max_turns being a failure.
		base.Status = result.StatusFailure
		base.ExitCode = result.ExitExecutionFailure
		base.Error = detail
	default:
		base.Status = result.StatusCancelled
		base.ExitCode = result.ExitCancelled
		base.Error = "cancelled by signal"
	}
	return base
}

// limitCheckInterval is how often the limit watcher samples the parser's
// progress. Coarse on purpose — turns and tokens move in chunks, and a few
// seconds of overshoot past the cap is acceptable for a backstop.
const limitCheckInterval = 3 * time.Second

// watchLimits polls the parser's accumulated turns / token usage and sends a
// reason on reached when a configured cap is exceeded, so the Run loop can
// shut the subprocess down. Agent-agnostic: agents whose parser surfaces
// these counters only at the very end (claude, which also self-limits via
// --max-turns) never trip it mid-run; agents that report incrementally
// (codex, which has no CLI cap) are bounded here. No-op when neither cap is
// set.
func watchLimits(ctx context.Context, parser OutputParser, maxTurns, tokenBudget int, reached chan<- string) {
	if maxTurns <= 0 && tokenBudget <= 0 {
		return
	}
	ticker := time.NewTicker(limitCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if msg, ok := limitExceeded(parser.State(), maxTurns, tokenBudget); ok {
				select {
				case reached <- msg:
				default:
				}
				return
			}
		}
	}
}

// limitExceeded reports whether the run has hit a configured turn or token
// cap, with a human-readable reason. Pure function — the watcher's decision
// logic, unit-tested without timers.
func limitExceeded(st ParsedState, maxTurns, tokenBudget int) (string, bool) {
	if maxTurns > 0 && st.Turns >= maxTurns {
		return fmt.Sprintf("reached its turn limit of %d", maxTurns), true
	}
	if tokenBudget > 0 {
		// Codex's input_tokens already includes its cached_input_tokens
		// (OpenAI reports cached as a subset of input, not a separate
		// bucket), so InputTokens+OutputTokens is the full count. Do NOT
		// add CacheReadTokens here — for Codex it would double-count the
		// cached portion. (Claude reports cache reads as a separate
		// additive bucket, but its parser surfaces usage only at the end,
		// so this watcher never trips for Claude regardless.)
		if used := st.TokenUsage.InputTokens + st.TokenUsage.OutputTokens; used >= tokenBudget {
			return fmt.Sprintf("reached its token budget of %d (used %d)", tokenBudget, used), true
		}
	}
	return "", false
}

// buildOutcome maps a subprocess exit to an Outcome. Some agents can
// exit 0 while reporting is_error in their output (e.g., max turns);
// both cases route through classifyFailure.
func buildOutcome(err error, state ParsedState, stderrText, binary string) result.Outcome {
	if err == nil && !state.IsError {
		return result.Outcome{
			Status:         result.StatusSuccess,
			ExitCode:       result.ExitSuccess,
			ChangesSummary: state.ChangesSummary,
			FilesChanged:   state.FilesChanged,
			TokenUsage:     state.TokenUsage,
			Turns:          state.Turns,
			PRTitle:        state.PRTitle,
			VerifyResult:   state.VerifyResult,
		}
	}
	return classifyFailure(err, state, stderrText, binary)
}

// isSignalKill reports whether the process was terminated by a signal rather
// than exiting with a status. Only then is an OOM in play — a plain non-zero
// exit is the agent's own decision and memory has nothing to do with it.
func isSignalKill(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	return ok && status.Signaled()
}

// classifyFailure picks exit code 2 for auth / rate-limit failures, 1 otherwise.
func classifyFailure(err error, state ParsedState, stderrText, binary string) result.Outcome {
	authFailure := state.IsAuthFailure || HasAuthKeyword(strings.ToLower(stderrText))

	exitCode := result.ExitExecutionFailure
	if authFailure {
		exitCode = result.ExitAuthFailure
	}

	return result.Outcome{
		Status:         result.StatusFailure,
		ExitCode:       exitCode,
		Error:          failureMessage(err, state, stderrText, binary),
		ChangesSummary: state.ChangesSummary,
		FilesChanged:   state.FilesChanged,
		TokenUsage:     state.TokenUsage,
		Turns:          state.Turns,
		PRTitle:        state.PRTitle,
		VerifyResult:   state.VerifyResult,
	}
}

// failureMessage builds the result.Error string, ordered most- to
// least-specific so the agent's own account of the failure always wins
// over a bare exit status. The raw "exit status N" branch is the last
// resort, reached only when the agent died without reporting anything.
func failureMessage(err error, state ParsedState, stderrText, binary string) string {
	switch {
	case state.FailureReason != "":
		// Tailored, actionable reason (e.g. hit max turns) — and the only
		// signal when the agent exits 0 yet reports is_error.
		return binary + " " + state.FailureReason
	case state.IsError && state.ChangesSummary != "":
		// The agent emitted a result event describing the failure in its
		// own words — prefer that over the exit status, which fires for
		// the same run and says nothing useful.
		// A message that opens with a machine-owned trailer (<review>,
		// <qa>) keeps its opening tag on a line of its own, so the
		// trailer's Strip still recognises the block and removes it
		// rather than leaving raw JSON in the error.
		sep := " "
		if strings.HasPrefix(strings.TrimSpace(state.ChangesSummary), "<") {
			sep = "\n"
		}
		return fmt.Sprintf("%s reported error:%s%s", binary, sep, state.ChangesSummary)
	case state.IsError && state.ErrorSubtype != "":
		// Classified error with no description — at least name the class
		// (e.g. error_during_execution) so the subtype isn't lost.
		return fmt.Sprintf("%s reported error: %s", binary, state.ErrorSubtype)
	case state.IsError:
		// The agent said it failed and said nothing else. On its own this is a
		// dead end — "opencode reported error" names no cause — so the stderr
		// tail is appended when there is one. It is the only remaining signal,
		// and a live opencode run reached exactly this branch with the
		// explanation sitting in stderr, unread.
		if tail := stderrTail(stderrText); tail != "" {
			return binary + " reported error — " + tail
		}
		return binary + " reported error"
	case err != nil && isExitError(err):
		// No result event at all: the agent died before reporting (crash,
		// early exit). "exit status 1" alone is useless, so append the
		// tail of its stderr as the best available detail.
		//
		// A signal death gets the cgroup's account of memory appended too.
		// "signal: killed" reads as a crash and sends the reader looking at
		// the agent, when the kernel may simply have killed it for memory —
		// a dead end that cost an evening on 2026-08-28. cgroupmem answers
		// it outright, INCLUDING when the answer is "not memory", and says
		// so plainly when the kernel cannot tell us.
		detail := stderrTail(stderrText)
		if mem := cgroupmem.Explain(isSignalKill(err)); mem != "" {
			if detail != "" {
				detail += " — "
			}
			detail += mem
		}
		if detail != "" {
			return fmt.Sprintf("%s exited with error: %v — %s", binary, err, detail)
		}
		return fmt.Sprintf("%s exited with error: %v", binary, err)
	case err != nil:
		return fmt.Sprintf("failed to run %s: %v", binary, err)
	default:
		return binary + " reported error with no detail"
	}
}

func isExitError(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr)
}

// stderrTail returns the last non-empty line of the agent's stderr,
// trimmed and rune-capped, for embedding in a failure message. Returns
// "" when stderr held nothing useful. This is the only failure detail
// available when the agent dies before emitting a result event, so a
// noisy tail still beats a bare "exit status 1"; the full stderr is
// echoed to the container log regardless.
func stderrTail(s string) string {
	const maxRunes = 200
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > maxRunes {
			return string(r[:maxRunes]) + "…"
		}
		return line
	}
	return ""
}
