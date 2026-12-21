package config

import (
	"strings"
	"testing"
)

// Review mode is a third AGENT_MODE, and its inputs are a contract of their
// own. These pin the two halves that matter: what review mode does NOT require
// (STEP_PROMPT — its work item is the diff), and what it will not run without
// (a baseline, because a review with no diff would report a clean bill of
// health for work it never saw).

func TestLoadReviewModeDoesNotRequireStepPrompt(t *testing.T) {
	setEnv(t, map[string]string{
		"WORK_DIR":            t.TempDir(),
		"ANTHROPIC_API_KEY":   "sk-ant-test",
		"AGENT_MODE":          ModeReview,
		"REVIEW_BASE_COMMITS": `{"0-acme/api":"abc123"}`,
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load in review mode: %s", err)
	}
	if cfg.Mode != ModeReview {
		t.Errorf("Mode = %q, want %q", cfg.Mode, ModeReview)
	}
	if cfg.StepPrompt != "" {
		t.Errorf("StepPrompt = %q, want empty — review mode builds its own prompt", cfg.StepPrompt)
	}
}

func TestLoadReviewModeLoadsEveryReviewInput(t *testing.T) {
	setEnv(t, map[string]string{
		"WORK_DIR":            t.TempDir(),
		"ANTHROPIC_API_KEY":   "sk-ant-test",
		"AGENT_MODE":          ModeReview,
		"REVIEW_SPEC":         `{"title":"Add login"}`,
		"REVIEW_PASSES":       "security, correctness ,security",
		"REVIEW_BASE_COMMITS": `{"0-acme/api":"abc123","1-acme/web":"def456"}`,
		"REVIEW_ROUND":        "3",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load in review mode: %s", err)
	}
	if cfg.ReviewSpec != `{"title":"Add login"}` {
		t.Errorf("ReviewSpec = %q", cfg.ReviewSpec)
	}
	// Duplicates and whitespace are the model of a comma-separated env var,
	// not an error worth failing a review over.
	if len(cfg.ReviewPasses) != 2 || cfg.ReviewPasses[0] != "security" || cfg.ReviewPasses[1] != "correctness" {
		t.Errorf("ReviewPasses = %v, want [security correctness]", cfg.ReviewPasses)
	}
	if cfg.ReviewBaseCommits["0-acme/api"] != "abc123" || cfg.ReviewBaseCommits["1-acme/web"] != "def456" {
		t.Errorf("ReviewBaseCommits = %v", cfg.ReviewBaseCommits)
	}
	if cfg.ReviewRound != 3 {
		t.Errorf("ReviewRound = %d, want 3", cfg.ReviewRound)
	}
}

// REVIEW_READONLY_MOUNTS is how a runner says it mounted every repository
// read-only, which is what lets a driver drop its own sandbox. Because a true
// value RELAXES a safeguard, only the two spellings the contract names count:
// "yes" — truthy for READ_ONLY — is deliberately not one of them, and neither
// is anything else a confused runner might send.
func TestLoadReviewModeParsesReadOnlyMounts(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"1", true},
		{"true", true},
		{"TRUE", true},
		{" True ", true},
		{"", false},
		{"0", false},
		{"yes", false},
		{"false", false},
		{"maybe", false},
	} {
		t.Run("REVIEW_READONLY_MOUNTS="+tc.raw, func(t *testing.T) {
			setEnv(t, map[string]string{
				"WORK_DIR":               t.TempDir(),
				"ANTHROPIC_API_KEY":      "sk-ant-test",
				"AGENT_MODE":             ModeReview,
				"REVIEW_BASE_COMMITS":    `{"0-acme/api":"abc123"}`,
				"REVIEW_READONLY_MOUNTS": tc.raw,
			})

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load: %s", err)
			}
			if cfg.ReviewReadOnlyMounts != tc.want {
				t.Errorf("ReviewReadOnlyMounts = %t for %q, want %t", cfg.ReviewReadOnlyMounts, tc.raw, tc.want)
			}
		})
	}
}

// The flag is a review-mode input. A batch run never reads it, so an
// implement container that happens to inherit it stays exactly as it was.
func TestLoadBatchModeIgnoresReadOnlyMounts(t *testing.T) {
	setEnv(t, map[string]string{
		"WORK_DIR":               t.TempDir(),
		"ANTHROPIC_API_KEY":      "sk-ant-test",
		"STEP_PROMPT":            "do the thing",
		"REVIEW_READONLY_MOUNTS": "1",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %s", err)
	}
	if cfg.ReviewReadOnlyMounts {
		t.Error("ReviewReadOnlyMounts is set in batch mode; it is a review-mode input")
	}
}

// Rounds 2 and 3 carry the previous round's still-open must-fix findings, so
// the reviewer can be asked, per finding, whether the problem is still in the
// code rather than being left to rediscover it (or quietly not to).
func TestLoadReviewModeParsesOpenFindings(t *testing.T) {
	setEnv(t, map[string]string{
		"WORK_DIR":            t.TempDir(),
		"ANTHROPIC_API_KEY":   "sk-ant-test",
		"AGENT_MODE":          ModeReview,
		"REVIEW_BASE_COMMITS": `{"0-acme/api":"abc123"}`,
		"REVIEW_ROUND":        "2",
		"REVIEW_OPEN_FINDINGS": `[{"key":"sec-unauthenticated-env-dump-app-js","parameter":"security",` +
			`"severity":"critical","location":"0-acme/api/app.js","what":"GET /env returns process.env with no auth"}]`,
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %s", err)
	}
	if len(cfg.ReviewOpenFindings) != 1 {
		t.Fatalf("ReviewOpenFindings = %+v, want the one open finding", cfg.ReviewOpenFindings)
	}
	f := cfg.ReviewOpenFindings[0]
	if f.Key != "sec-unauthenticated-env-dump-app-js" || f.Parameter != "security" ||
		f.Severity != "critical" || f.Location != "0-acme/api/app.js" ||
		!strings.Contains(f.What, "process.env") {
		t.Errorf("ReviewOpenFindings[0] = %+v, want every field carried through", f)
	}
}

// Round 1 has nothing open, and that is the absence of the variable rather
// than an error.
func TestLoadReviewModeAcceptsNoOpenFindings(t *testing.T) {
	setEnv(t, map[string]string{
		"WORK_DIR":            t.TempDir(),
		"ANTHROPIC_API_KEY":   "sk-ant-test",
		"AGENT_MODE":          ModeReview,
		"REVIEW_BASE_COMMITS": `{"0-acme/api":"abc123"}`,
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %s", err)
	}
	if len(cfg.ReviewOpenFindings) != 0 {
		t.Errorf("ReviewOpenFindings = %+v, want none on a first round", cfg.ReviewOpenFindings)
	}
}

// A malformed list fails the load the way a malformed baseline does: the
// runner meant the reviewer to see these findings, and a round that silently
// dropped them could report the change clean while every one of them stands.
func TestLoadReviewModeRejectsMalformedOpenFindings(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"not json", "not json"},
		{"an object rather than an array", `{"key":"sec-1"}`},
		{"a truncated array", `[{"key":"sec-1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, map[string]string{
				"WORK_DIR":             t.TempDir(),
				"ANTHROPIC_API_KEY":    "sk-ant-test",
				"AGENT_MODE":           ModeReview,
				"REVIEW_BASE_COMMITS":  `{"0-acme/api":"abc123"}`,
				"REVIEW_OPEN_FINDINGS": tc.value,
			})
			if _, err := Load(); err == nil {
				t.Fatal("Load accepted an unreadable REVIEW_OPEN_FINDINGS")
			} else if !strings.Contains(err.Error(), "REVIEW_OPEN_FINDINGS") {
				t.Errorf("error %q should name REVIEW_OPEN_FINDINGS", err)
			}
		})
	}
}

// REVIEW_VERIFY_RESULT carries the implementer's own build/test result into
// the round, so the reviewer knows what was claimed and — on read-only mounts
// — can run the same commands itself.
func TestLoadReviewModeParsesTheVerifyResult(t *testing.T) {
	setEnv(t, map[string]string{
		"WORK_DIR":            t.TempDir(),
		"ANTHROPIC_API_KEY":   "sk-ant-test",
		"AGENT_MODE":          ModeReview,
		"REVIEW_BASE_COMMITS": `{"0-acme/api":"abc123"}`,
		"REVIEW_VERIFY_RESULT": `{"ran":true,"passed":false,"command":"go test ./...","pre_existing":true,
			"steps":[{"repo":"0-acme/api","command":"go test ./...","passed":false},
			         {"repo":"1-acme/web","command":"npm test","passed":true}]}`,
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %s", err)
	}
	v := cfg.ReviewVerifyResult
	if v == nil {
		t.Fatal("ReviewVerifyResult is nil")
	}
	if !v.Ran || v.Passed || v.Command != "go test ./..." || !v.PreExisting {
		t.Errorf("rollup = %+v", *v)
	}
	if len(v.Steps) != 2 {
		t.Fatalf("Steps = %+v, want one per repository", v.Steps)
	}
	if v.Steps[0].Repo != "0-acme/api" || v.Steps[0].Command != "go test ./..." || v.Steps[0].Passed {
		t.Errorf("Steps[0] = %+v", v.Steps[0])
	}
	if v.Steps[1].Repo != "1-acme/web" || v.Steps[1].Command != "npm test" || !v.Steps[1].Passed {
		t.Errorf("Steps[1] = %+v", v.Steps[1])
	}
}

func TestLoadReviewModeAcceptsNoVerifyResult(t *testing.T) {
	setEnv(t, map[string]string{
		"WORK_DIR":            t.TempDir(),
		"ANTHROPIC_API_KEY":   "sk-ant-test",
		"AGENT_MODE":          ModeReview,
		"REVIEW_BASE_COMMITS": `{"0-acme/api":"abc123"}`,
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %s", err)
	}
	if cfg.ReviewVerifyResult != nil {
		t.Errorf("ReviewVerifyResult = %+v, want nil when the runner sent none", cfg.ReviewVerifyResult)
	}
}

// A malformed value is IGNORED, not fatal — the opposite of
// REVIEW_OPEN_FINDINGS above, and deliberately so. This field is advisory: the
// reviewer is told in the prompt that it is the implementer's own unchecked
// claim. Failing the load would throw away the entire examination to protect a
// line of context, which is a strictly worse outcome than reviewing without it.
func TestLoadReviewModeIgnoresAMalformedVerifyResult(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"not json", "not json"},
		{"an array rather than an object", `[{"ran":true}]`},
		{"a truncated object", `{"ran":true,`},
		{"a field of the wrong type", `{"ran":"yes"}`},
		// `null` unmarshals without error, so it has to be rejected
		// explicitly: taken as a result it would tell the reviewer the
		// implementer reported running nothing, which is a claim the runner
		// never made.
		{"a JSON null", `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, map[string]string{
				"WORK_DIR":             t.TempDir(),
				"ANTHROPIC_API_KEY":    "sk-ant-test",
				"AGENT_MODE":           ModeReview,
				"REVIEW_BASE_COMMITS":  `{"0-acme/api":"abc123"}`,
				"REVIEW_VERIFY_RESULT": tc.value,
			})
			cfg, err := Load()
			if err != nil {
				t.Fatalf("an unreadable REVIEW_VERIFY_RESULT failed the load: %s", err)
			}
			if cfg.ReviewVerifyResult != nil {
				t.Errorf("ReviewVerifyResult = %+v, want nil", cfg.ReviewVerifyResult)
			}
		})
	}
}

// Without a baseline there is no diff, and a review of nothing would report a
// clean bill of health for work it never saw.
func TestLoadReviewModeRequiresBaseCommits(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"absent", ""},
		{"malformed", "not json"},
		{"empty object", "{}"},
		{"empty commit", `{"0-acme/api":""}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, map[string]string{
				"WORK_DIR":            t.TempDir(),
				"ANTHROPIC_API_KEY":   "sk-ant-test",
				"AGENT_MODE":          ModeReview,
				"REVIEW_BASE_COMMITS": tc.value,
			})
			if _, err := Load(); err == nil {
				t.Fatal("Load succeeded with no usable baseline")
			} else if !strings.Contains(err.Error(), "REVIEW_BASE_COMMITS") {
				t.Errorf("error %q should name REVIEW_BASE_COMMITS", err)
			}
		})
	}
}

// An absent or unreadable pass list is the shipped default rather than "no
// passes": a review asked to run nothing reports nothing and looks clean.
func TestLoadReviewModeDefaultsThePassList(t *testing.T) {
	setEnv(t, map[string]string{
		"WORK_DIR":            t.TempDir(),
		"ANTHROPIC_API_KEY":   "sk-ant-test",
		"AGENT_MODE":          ModeReview,
		"REVIEW_BASE_COMMITS": `{"0-acme/api":"abc123"}`,
		"REVIEW_PASSES":       "  , ",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %s", err)
	}
	if len(cfg.ReviewPasses) != 2 {
		t.Errorf("ReviewPasses = %v, want the default pair", cfg.ReviewPasses)
	}
	if cfg.ReviewRound != 1 {
		t.Errorf("ReviewRound = %d, want 1 when REVIEW_ROUND is absent", cfg.ReviewRound)
	}
}

// A pass name this image cannot run is DROPPED, not carried. Carried through,
// it reaches the prompt as a pass the agent is asked to run and the trailer
// instruction as a parameter it may report against — producing findings under
// a parameter no consumer can map. This is the newer-runner / older-image
// shape, and it has to stay visible rather than quiet.
func TestLoadReviewModeDropsUnknownPasses(t *testing.T) {
	setEnv(t, map[string]string{
		"WORK_DIR":            t.TempDir(),
		"ANTHROPIC_API_KEY":   "sk-ant-test",
		"AGENT_MODE":          ModeReview,
		"REVIEW_BASE_COMMITS": `{"0-acme/api":"abc123"}`,
		"REVIEW_PASSES":       "security,accessibility,correctness",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %s", err)
	}
	for _, p := range cfg.ReviewPasses {
		if !knownReviewPasses[p] {
			t.Errorf("ReviewPasses carries %q, which maps to no parameter this image can report", p)
		}
	}
	if len(cfg.ReviewPasses) != 2 {
		t.Errorf("ReviewPasses = %v, want the two runnable passes", cfg.ReviewPasses)
	}
}

// Every name unknown is the same as none supplied: the shipped default, not a
// review that runs nothing and looks clean.
func TestLoadReviewModeFallsBackWhenEveryPassIsUnknown(t *testing.T) {
	setEnv(t, map[string]string{
		"WORK_DIR":            t.TempDir(),
		"ANTHROPIC_API_KEY":   "sk-ant-test",
		"AGENT_MODE":          ModeReview,
		"REVIEW_BASE_COMMITS": `{"0-acme/api":"abc123"}`,
		"REVIEW_PASSES":       "accessibility,localisation",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %s", err)
	}
	if len(cfg.ReviewPasses) != len(defaultReviewPasses) {
		t.Errorf("ReviewPasses = %v, want the default pair", cfg.ReviewPasses)
	}
}

// Every key is joined onto WORK_DIR and handed to git -C. A key that escapes
// the work dir would point the review at a repository outside the Step's
// workspace, so it is rejected rather than resolved.
func TestLoadReviewModeRejectsBaseCommitKeysOutsideTheWorkDir(t *testing.T) {
	for _, key := range []string{"../elsewhere", "/etc", "0-acme/../../etc"} {
		t.Run(key, func(t *testing.T) {
			setEnv(t, map[string]string{
				"WORK_DIR":            t.TempDir(),
				"ANTHROPIC_API_KEY":   "sk-ant-test",
				"AGENT_MODE":          ModeReview,
				"REVIEW_BASE_COMMITS": `{"` + key + `":"abc123"}`,
			})
			if _, err := Load(); err == nil {
				t.Fatalf("Load accepted the escaping key %q", key)
			} else if !strings.Contains(err.Error(), "WORK_DIR") {
				t.Errorf("error %q should say the key must sit inside WORK_DIR", err)
			}
		})
	}
}

// A value that is not a mode must still fail at startup — the point of the
// switch is that a typo is caught before a container does an hour of work in
// the wrong mode.
func TestLoadRejectsAnUnknownMode(t *testing.T) {
	setEnv(t, map[string]string{
		"STEP_PROMPT":       "do the thing",
		"WORK_DIR":          t.TempDir(),
		"ANTHROPIC_API_KEY": "sk-ant-test",
		"AGENT_MODE":        "reviewish",
	})
	_, err := Load()
	if err == nil {
		t.Fatal("Load accepted an unknown AGENT_MODE")
	}
	if !strings.Contains(err.Error(), "AGENT_MODE") {
		t.Errorf("error %q should name AGENT_MODE", err)
	}
}

func TestLoadReviewModeAcceptsTheDeployPass(t *testing.T) {
	setEnv(t, map[string]string{
		"WORK_DIR":            t.TempDir(),
		"ANTHROPIC_API_KEY":   "sk-ant-test",
		"AGENT_MODE":          ModeReview,
		"REVIEW_BASE_COMMITS": `{"0-acme/api":"abc123"}`,
		"REVIEW_PASSES":       "security,correctness,spec,deploy",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %s", err)
	}
	if strings.Join(cfg.ReviewPasses, ",") != "security,correctness,spec,deploy" {
		t.Errorf("ReviewPasses = %v, want deploy kept", cfg.ReviewPasses)
	}
}

// The round's log says how much of the implementer's result agentbox itself
// rechecked, and says nothing when there are no steps to count.
func TestLoadReviewModeLogsTheRecheckCounts(t *testing.T) {
	const prefix = "[agentbox] review: implementer verify result:"
	for _, tc := range []struct{ name, value, want string }{
		{"no result", "", ""},
		{"a rollup without steps", `{"ran":true,"passed":true,"command":"go test ./..."}`, ""},
		{"an empty step list", `{"ran":true,"passed":true,"steps":[]}`, ""},
		{
			"steps, some rechecked",
			`{"ran":true,"passed":false,"steps":[
				{"repo":"0-a/api","passed":true,"recheck_ran":true,"recheck_passed":true},
				{"repo":"1-a/web","passed":true,"recheck_ran":true,"recheck_passed":false},
				{"repo":"2-a/cli","passed":true,"recheck_ran":true,"recheck_passed":true},
				{"repo":"3-a/lib","passed":false},
				{"repo":"4-a/doc","passed":true,"recheck_passed":true}]}`,
			prefix + " 5 step(s), 3 rechecked by agentbox (2 passed, 1 failed)\n",
		},
		{
			"one step rechecked and passing",
			`{"ran":true,"passed":true,"steps":[{"repo":"0-a/api","passed":true,"recheck_ran":true,"recheck_passed":true}]}`,
			prefix + " 1 step(s), 1 rechecked by agentbox (1 passed, 0 failed)\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, map[string]string{
				"WORK_DIR":             t.TempDir(),
				"ANTHROPIC_API_KEY":    "sk-ant-test",
				"AGENT_MODE":           ModeReview,
				"REVIEW_BASE_COMMITS":  `{"0-acme/api":"abc123"}`,
				"REVIEW_VERIFY_RESULT": tc.value,
			})
			var loadErr error
			stderr := captureStderr(t, func() { _, loadErr = Load() })
			if loadErr != nil {
				t.Fatalf("Load: %s", loadErr)
			}
			var got string
			for _, line := range strings.SplitAfter(stderr, "\n") {
				if strings.HasPrefix(line, prefix) {
					got += line
				}
			}
			if got != tc.want {
				t.Errorf("logged %q, want %q", got, tc.want)
			}
		})
	}
}
