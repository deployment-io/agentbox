package agent

import (
	"strings"
	"testing"
)

// buildEnv must strip agentbox's own input-contract vars (consumed by
// config.Load, not the agent CLI) from the subprocess env. STEP_PROMPT in
// particular carries quotes/newlines that break Codex's shell-env snapshot.
func TestBuildEnv_StripsAgentboxInputVars(t *testing.T) {
	t.Setenv("STEP_PROMPT", `Add a /health route returning {"status":"ok"}`)
	t.Setenv("PREVIOUS_STEPS_SUMMARY", "summary of earlier steps")
	t.Setenv("RUN_DEADLINE", "1766200000")
	t.Setenv("CODEX_API_KEY", "sk-test-123")
	t.Setenv("GOMODCACHE", "/cache/mod")

	env := buildEnv()

	for _, kv := range env {
		if strings.HasPrefix(kv, "STEP_PROMPT=") {
			t.Error("STEP_PROMPT must be stripped from the agent subprocess env")
		}
		if strings.HasPrefix(kv, "PREVIOUS_STEPS_SUMMARY=") {
			t.Error("PREVIOUS_STEPS_SUMMARY must be stripped from the agent subprocess env")
		}
		if strings.HasPrefix(kv, "RUN_DEADLINE=") {
			t.Error("RUN_DEADLINE must be stripped from the agent subprocess env")
		}
	}

	// Credentials and toolchain/cache vars the agent needs must survive.
	if !envContains(env, "CODEX_API_KEY=sk-test-123") {
		t.Error("CODEX_API_KEY must be forwarded to the agent")
	}
	if !envContains(env, "GOMODCACHE=/cache/mod") {
		t.Error("GOMODCACHE must be forwarded to the agent")
	}
}

// The review inputs are agentbox's contract too, and they carry exactly the
// content that breaks Codex's shell-environment snapshot: REVIEW_SPEC is
// free-form prose or JSON with embedded quotes and newlines, and
// REVIEW_BASE_COMMITS is a JSON object and REVIEW_OPEN_FINDINGS a JSON array
// of prose. The agent receives the diff, the spec, the pass list and the open
// findings folded into the prompt it is given, so forwarding them is pointless
// as well as dangerous.
func TestBuildEnv_StripsReviewInputVars(t *testing.T) {
	t.Setenv("REVIEW_SPEC", "{\"title\":\"Add \\\"login\\\"\",\n\"goal\":\"x\"}")
	t.Setenv("REVIEW_PASSES", "security,correctness")
	t.Setenv("REVIEW_BASE_COMMITS", `{"0-acme/api":"abc123"}`)
	t.Setenv("REVIEW_ROUND", "2")
	t.Setenv("REVIEW_OPEN_FINDINGS", `[{"key":"sec-env-dump","what":"GET /env returns process.env"}]`)
	t.Setenv("REVIEW_READONLY_MOUNTS", "1")
	t.Setenv("REVIEW_RUN_BASE_COMMITS", `{"0-acme/api":"def456"}`)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")

	env := buildEnv()

	for _, key := range []string{"REVIEW_SPEC", "REVIEW_PASSES", "REVIEW_BASE_COMMITS", "REVIEW_ROUND", "REVIEW_OPEN_FINDINGS", "REVIEW_READONLY_MOUNTS", "REVIEW_RUN_BASE_COMMITS"} {
		for _, kv := range env {
			if strings.HasPrefix(kv, key+"=") {
				t.Errorf("%s must be stripped from the agent subprocess env", key)
			}
		}
	}
	if !envContains(env, "ANTHROPIC_API_KEY=sk-ant-test") {
		t.Error("the credential must still be forwarded to the agent")
	}
}

// QA-mode inputs reach the agent folded into the QA prompt, never through
// its environment — QA_TARGET, QA_URLS, QA_BACKENDS and QA_PREVIEWS included.
func TestBuildEnv_StripsQAInputVars(t *testing.T) {
	t.Setenv("QA_SPEC", "{\"Acceptance\":[\"the \\\"home\\\" page loads\"]}")
	t.Setenv("QA_REPOSITORIES", "0-acme/website")
	t.Setenv("QA_TARGET", "production")
	t.Setenv("QA_URLS", "0-acme/website=https://acme.example")
	t.Setenv("QA_BACKENDS", `[{"repository":"1-acme/api","url":"https://d1.cloudfront.net","health_url":"https://d1.cloudfront.net/healthz"}]`)
	t.Setenv("QA_PREVIEWS", `[{"repository":"0-acme/web","kind":"site","url":"https://d1.cloudfront.net"}]`)
	t.Setenv("QA_API_REQUEST_TOOL", "1")
	t.Setenv("QA_API_SIGN_IN_TOOL", "1")
	t.Setenv("QA_EVIDENCE", "1")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")

	env := buildEnv()

	for _, key := range []string{"QA_SPEC", "QA_REPOSITORIES", "QA_TARGET", "QA_URLS", "QA_BACKENDS", "QA_PREVIEWS", "QA_API_REQUEST_TOOL", "QA_API_SIGN_IN_TOOL", "QA_EVIDENCE"} {
		for _, kv := range env {
			if strings.HasPrefix(kv, key+"=") {
				t.Errorf("%s must be stripped from the agent subprocess env", key)
			}
		}
	}
	if !envContains(env, "ANTHROPIC_API_KEY=sk-ant-test") {
		t.Error("the credential must still be forwarded to the agent")
	}
}

func envContains(env []string, kv string) bool {
	for _, e := range env {
		if e == kv {
			return true
		}
	}
	return false
}
