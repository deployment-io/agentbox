package config

import (
	"strings"
	"testing"
)

// REVIEW_RUN_BASE_COMMITS says where THIS run started on a re-run that
// continued an open pull request. It only tells the reviewer where to start,
// so every way it can be wrong ignores the whole variable with a warning
// rather than failing the review.

func runBaseCommitsEnv(workDir, value, mode string) map[string]string {
	env := map[string]string{
		"WORK_DIR":                workDir,
		"ANTHROPIC_API_KEY":       "sk-ant-test",
		"AGENT_MODE":              mode,
		"REVIEW_RUN_BASE_COMMITS": value,
	}
	if mode == ModeReview {
		env["REVIEW_BASE_COMMITS"] = `{"0-acme/api":"abc123","1-acme/web":"def456"}`
	} else {
		env["STEP_PROMPT"] = "do the thing"
	}
	return env
}

func loadCapturingStderr(t *testing.T) (*Config, string) {
	t.Helper()
	var cfg *Config
	var err error
	stderr := captureStderr(t, func() { cfg, err = Load() })
	if err != nil {
		t.Fatalf("Load must not fail on REVIEW_RUN_BASE_COMMITS: %s", err)
	}
	return cfg, stderr
}

func TestLoadReviewModeParsesRunBaseCommits(t *testing.T) {
	setEnv(t, runBaseCommitsEnv(t.TempDir(), `{"0-acme/api":"aaa111","1-acme/web":"bbb222"}`, ModeReview))

	cfg, stderr := loadCapturingStderr(t)
	if len(cfg.ReviewRunBaseCommits) != 2 || cfg.ReviewRunBaseCommits["0-acme/api"] != "aaa111" || cfg.ReviewRunBaseCommits["1-acme/web"] != "bbb222" {
		t.Errorf("ReviewRunBaseCommits = %v", cfg.ReviewRunBaseCommits)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want nothing", stderr)
	}
}

func TestLoadReviewModeIgnoresAnUnusableRunBaseCommits(t *testing.T) {
	for name, tc := range map[string]struct{ value, warning string }{
		"invalid JSON":       {`{"0-acme/api":`, "warning: ignoring malformed REVIEW_RUN_BASE_COMMITS"},
		"missing repository": {`{"0-acme/api":"aaa111"}`, `warning: ignoring REVIEW_RUN_BASE_COMMITS: it has no commit for repository "1-acme/web"`},
		"blank commit":       {`{"0-acme/api":"aaa111","1-acme/web":"  "}`, `warning: ignoring REVIEW_RUN_BASE_COMMITS: it has no commit for repository "1-acme/web"`},
	} {
		t.Run(name, func(t *testing.T) {
			setEnv(t, runBaseCommitsEnv(t.TempDir(), tc.value, ModeReview))
			cfg, stderr := loadCapturingStderr(t)
			if cfg.ReviewRunBaseCommits != nil {
				t.Errorf("ReviewRunBaseCommits = %v, want the whole variable ignored", cfg.ReviewRunBaseCommits)
			}
			if !strings.Contains(stderr, tc.warning) {
				t.Errorf("stderr = %q, want %q", stderr, tc.warning)
			}
			if len(cfg.ReviewBaseCommits) != 2 {
				t.Errorf("ReviewBaseCommits = %v, want it untouched", cfg.ReviewBaseCommits)
			}
		})
	}
}

func TestLoadReviewModeDropsRunBaseCommitsKeysNotInTheBase(t *testing.T) {
	setEnv(t, runBaseCommitsEnv(t.TempDir(), `{"0-acme/api":"aaa111","1-acme/web":"bbb222","2-acme/extra":"ccc333"}`, ModeReview))

	cfg, _ := loadCapturingStderr(t)
	if len(cfg.ReviewRunBaseCommits) != 2 || cfg.ReviewRunBaseCommits["0-acme/api"] != "aaa111" || cfg.ReviewRunBaseCommits["1-acme/web"] != "bbb222" {
		t.Errorf("ReviewRunBaseCommits = %v, want only the base repositories", cfg.ReviewRunBaseCommits)
	}
}

func TestLoadIgnoresRunBaseCommitsOutsideReviewMode(t *testing.T) {
	for _, mode := range []string{ModeBatch, ModeInteractive} {
		t.Run(mode, func(t *testing.T) {
			setEnv(t, runBaseCommitsEnv(t.TempDir(), `{"0-acme/api":`, mode))
			cfg, stderr := loadCapturingStderr(t)
			if cfg.ReviewRunBaseCommits != nil {
				t.Errorf("ReviewRunBaseCommits = %v in %s mode, want nil", cfg.ReviewRunBaseCommits, mode)
			}
			if strings.Contains(stderr, "REVIEW_RUN_BASE_COMMITS") {
				t.Errorf("stderr mentions REVIEW_RUN_BASE_COMMITS in %s mode: %q", mode, stderr)
			}
		})
	}
}
