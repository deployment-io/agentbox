package verify

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deployment-io/agentbox/internal/result"
)

func passedStep(rel string) result.VerifyStep {
	return result.VerifyStep{Repo: rel, Command: checkCmd, Passed: true}
}

func recheckOpts(workDir string, log *bytes.Buffer, startCommits map[string]string) Options {
	opts := Options{
		WorkDir:      workDir,
		StartCommits: startCommits,
		RunDeadline:  time.Now().Add(time.Hour),
	}
	if log != nil {
		opts.Log = log
	}
	return opts
}

// The recheck runs on the FINAL code: an uncommitted change that makes the
// command pass is what it checks, not the start commit where it fails.
func TestRecheckRunsOnTheFinalCode(t *testing.T) {
	mustGit(t)
	workDir := newWorkDir(t)
	repo, startSHA := newRepo(t, workDir, "0-acme/api", 1)
	repo.writeCheck(0) // the implementer's uncommitted fix

	var log bytes.Buffer
	opts := recheckOpts(workDir, &log, nil)
	vr := &result.VerifyResult{Ran: true, Passed: true, Command: checkCmd, Steps: []result.VerifyStep{passedStep(repo.rel)}}
	Recheck(context.Background(), vr, opts)

	s := vr.Steps[0]
	if !s.RecheckRan || !s.RecheckPassed || s.RecheckTail != "" {
		t.Errorf("step = %+v, want a passing recheck", s)
	}
	want := "[agentbox] verify: 0-acme/api passed; rechecking on the final code\n[agentbox] verify: 0-acme/api recheck passed\n"
	if log.String() != want {
		t.Errorf("log = %q, want %q", log.String(), want)
	}

	// The same command on the start commit fails, so the pass above came from
	// the working tree.
	ran, passed, _, err := opts.withDefaults().run(context.Background(), repo.dir, startSHA, checkCmd, time.Now().Add(time.Minute))
	if !ran || passed {
		t.Fatalf("start commit run: ran=%v passed=%v err=%v, want a failure", ran, passed, err)
	}
}

// The runner commits from the working tree after agentbox exits, so the
// recheck must leave the tree, the index, HEAD and the stash exactly as they
// were — untracked files, staged and unstaged changes included.
func TestRecheckLeavesTheRepositoryUntouched(t *testing.T) {
	mustGit(t)
	workDir := newWorkDir(t)
	repo, _ := newRepo(t, workDir, "0-acme/api", 1)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(repo.dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("stashed.txt", "stash me\n")
	repo.git("add", "stashed.txt")
	repo.git("stash", "push", "-q")
	write("staged.txt", "staged\n")
	repo.git("add", "staged.txt")
	repo.writeCheck(0) // unstaged
	write("untracked.txt", "new\n")
	if err := os.MkdirAll(filepath.Join(repo.dir, "newdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("newdir/also.txt", "new\n")

	indexPath := filepath.Join(repo.dir, ".git", "index")
	state := func() (string, []byte) {
		index, err := os.ReadFile(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join([]string{
			repo.git("--no-optional-locks", "status", "--porcelain", "--untracked-files=all"),
			repo.git("rev-parse", "HEAD"),
			repo.git("symbolic-ref", "HEAD"),
			repo.git("stash", "list", "--format=%H %s"),
			repo.git("for-each-ref"),
			repo.git("worktree", "list", "--porcelain"),
		}, "\n---\n"), index
	}
	beforeState, beforeIndex := state()

	vr := &result.VerifyResult{Ran: true, Passed: true, Steps: []result.VerifyStep{passedStep(repo.rel)}}
	Recheck(context.Background(), vr, recheckOpts(workDir, nil, nil))
	if !vr.Steps[0].RecheckRan || !vr.Steps[0].RecheckPassed {
		t.Fatalf("step = %+v, want a passing recheck", vr.Steps[0])
	}

	afterState, afterIndex := state()
	if !bytes.Equal(beforeIndex, afterIndex) {
		t.Error("the index file changed")
	}
	if beforeState != afterState {
		t.Errorf("repository state changed:\nbefore:\n%s\nafter:\n%s", beforeState, afterState)
	}
	if entries, _ := os.ReadDir(filepath.Join(workDir, tmpDirRel)); len(entries) != 0 {
		t.Errorf("scratch dir left behind: %v", entries)
	}
}

// Only passing steps are rechecked, and a recheck that fails is recorded as
// evidence without touching Passed, PreExisting or the rollup the runner's
// commit gate reads.
func TestRecheckNeverChangesTheGate(t *testing.T) {
	mustGit(t)
	workDir := newWorkDir(t)
	failing, _ := newRepo(t, workDir, "0-acme/api", 1)
	claimed, _ := newRepo(t, workDir, "1-acme/web", 1) // claims a pass it doesn't have

	var log bytes.Buffer
	vr := &result.VerifyResult{
		Ran: true, Passed: false, PreExisting: true, Command: checkCmd,
		Steps: []result.VerifyStep{failedStep(failing.rel), passedStep(claimed.rel)},
	}
	Recheck(context.Background(), vr, recheckOpts(workDir, &log, nil))

	if vr.Passed || !vr.PreExisting {
		t.Errorf("rollup changed: passed=%v pre_existing=%v", vr.Passed, vr.PreExisting)
	}
	if s := vr.Steps[0]; s.RecheckRan || s.Passed {
		t.Errorf("failing step = %+v, want it untouched and not rechecked", s)
	}
	s := vr.Steps[1]
	if !s.Passed || !s.RecheckRan || s.RecheckPassed || !strings.Contains(s.RecheckTail, "check exit=1") {
		t.Errorf("passing step = %+v, want Passed kept and a failed recheck with its tail", s)
	}
	if strings.Contains(log.String(), "0-acme/api") {
		t.Errorf("the failing step was rechecked:\n%s", log.String())
	}
	if !strings.Contains(log.String(), "[agentbox] verify: 1-acme/web recheck FAILED\n") {
		t.Errorf("log = %q", log.String())
	}
}

// Without a RUN_DEADLINE in the future there is no telling how long the
// runner will wait, so nothing runs.
func TestRecheckSkipsWithoutARunDeadline(t *testing.T) {
	mustGit(t)
	workDir := newWorkDir(t)
	repo, _ := newRepo(t, workDir, "0-acme/api", 0)
	for _, tc := range []struct {
		name     string
		deadline time.Time
	}{
		{"missing or unparseable", time.Time{}},
		{"in the past", time.Now().Add(-time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			opts := recheckOpts(workDir, &log, nil)
			opts.RunDeadline = tc.deadline
			vr := &result.VerifyResult{Ran: true, Passed: true, Steps: []result.VerifyStep{passedStep(repo.rel)}}
			Recheck(context.Background(), vr, opts)
			if vr.Steps[0].RecheckRan {
				t.Error("a step was rechecked without a deadline")
			}
			if log.String() != "[agentbox] verify: recheck skipped: no RUN_DEADLINE\n" {
				t.Errorf("log = %q", log.String())
			}
		})
	}
}

// The budget ends recheckDeadlineMargin before RUN_DEADLINE; a step that
// cannot start before then is reported as not run.
func TestRecheckBudgetStopsFurtherSteps(t *testing.T) {
	mustGit(t)
	workDir := newWorkDir(t)
	slow, _ := newRepo(t, workDir, "0-acme/api", 0)
	next, _ := newRepo(t, workDir, "1-acme/web", 0)

	var log bytes.Buffer
	opts := recheckOpts(workDir, &log, nil)
	opts.RunDeadline = time.Now().Add(recheckDeadlineMargin + 500*time.Millisecond)
	first := passedStep(slow.rel)
	first.Command = "sleep 5"
	vr := &result.VerifyResult{Ran: true, Passed: true, Steps: []result.VerifyStep{first, passedStep(next.rel)}}

	start := time.Now()
	Recheck(context.Background(), vr, opts)
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Errorf("recheck took %s; the budget did not cut the slow step short", elapsed)
	}
	for i, s := range vr.Steps {
		if s.RecheckRan {
			t.Errorf("step %d ran past the budget: %+v", i, s)
		}
	}
	if !strings.Contains(log.String(), "[agentbox] verify: 1-acme/web recheck did not complete (budget exhausted)\n") {
		t.Errorf("log = %q", log.String())
	}
}

// recheck_* fields are agentbox's to state; whatever the agent wrote is wiped,
// on every path.
func TestAgentAssertedRecheckClaimsAreDiscarded(t *testing.T) {
	claim := func(s result.VerifyStep) result.VerifyStep {
		s.RecheckRan, s.RecheckPassed, s.RecheckTail = true, true, "trust me"
		return s
	}
	for _, tc := range []struct {
		name string
		vr   *result.VerifyResult
		opts Options
	}{
		{"nothing ran", &result.VerifyResult{Ran: false, Steps: []result.VerifyStep{claim(passedStep("0-acme/api"))}}, Options{}},
		{"a failed step", &result.VerifyResult{Ran: true, Steps: []result.VerifyStep{claim(failedStep("0-acme/api"))}}, Options{}},
		{"no deadline", &result.VerifyResult{Ran: true, Passed: true, Steps: []result.VerifyStep{claim(passedStep("0-acme/api"))}}, Options{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			Recheck(context.Background(), tc.vr, tc.opts)
			for _, s := range tc.vr.Steps {
				if s.RecheckRan || s.RecheckPassed || s.RecheckTail != "" {
					t.Errorf("claim survived: %+v", s)
				}
			}
		})
	}

	// Annotate clears them too, so a run that never reaches Recheck carries
	// none either.
	vr := &result.VerifyResult{Ran: false, Steps: []result.VerifyStep{claim(passedStep("0-acme/api"))}}
	Annotate(context.Background(), vr, Options{})
	if s := vr.Steps[0]; s.RecheckRan || s.RecheckPassed || s.RecheckTail != "" {
		t.Errorf("Annotate kept the claim: %+v", s)
	}
}

// A single-repo run reports a passing rollup alone; it is rechecked as that
// repository's step. With two repositories there is no telling which one the
// rollup is about.
func TestRecheckSynthesisesTheSoleRepoStep(t *testing.T) {
	mustGit(t)
	workDir := newWorkDir(t)
	api, apiSHA := newRepo(t, workDir, "0-acme/api", 0)

	vr := &result.VerifyResult{Ran: true, Passed: true, Command: checkCmd}
	Recheck(context.Background(), vr, recheckOpts(workDir, nil, map[string]string{api.dir: apiSHA}))
	if len(vr.Steps) != 1 {
		t.Fatalf("Steps = %+v, want one synthesised step", vr.Steps)
	}
	if s := vr.Steps[0]; s.Repo != api.rel || s.Command != checkCmd || !s.Passed || !s.RecheckRan || !s.RecheckPassed {
		t.Errorf("step = %+v", s)
	}

	web, webSHA := newRepo(t, workDir, "1-acme/web", 0)
	var log bytes.Buffer
	vr = &result.VerifyResult{Ran: true, Passed: true, Command: checkCmd}
	Recheck(context.Background(), vr, recheckOpts(workDir, &log, map[string]string{api.dir: apiSHA, web.dir: webSHA}))
	if len(vr.Steps) != 0 || log.Len() != 0 {
		t.Errorf("two repos: Steps = %+v, log = %q, want nothing", vr.Steps, log.String())
	}
}

// A cancelled run rechecks nothing and says so.
func TestRecheckHonoursACancelledContext(t *testing.T) {
	mustGit(t)
	workDir := newWorkDir(t)
	repo, _ := newRepo(t, workDir, "0-acme/api", 0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var log bytes.Buffer
	vr := &result.VerifyResult{Ran: true, Passed: true, Steps: []result.VerifyStep{passedStep(repo.rel)}}
	Recheck(ctx, vr, recheckOpts(workDir, &log, nil))
	if vr.Steps[0].RecheckRan {
		t.Error("a step was rechecked after cancellation")
	}
	if !strings.Contains(log.String(), "[agentbox] verify: 0-acme/api recheck did not complete (context canceled)\n") {
		t.Errorf("log = %q", log.String())
	}
}

// A repository that asks for signed commits must not break the snapshot: it is
// an unreferenced commit agentbox makes for itself, never signed. Whether
// commit-tree honours commit.gpgSign depends on the git version, so this only
// fails without --no-gpg-sign where it does.
func TestRecheckIgnoresCommitSigningConfig(t *testing.T) {
	mustGit(t)
	workDir := newWorkDir(t)
	repo, _ := newRepo(t, workDir, "0-acme/api", 1)
	if _, err := gitOutput(context.Background(), repo.dir, nil, "config", "commit.gpgsign", "true"); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutput(context.Background(), repo.dir, nil, "config", "gpg.program", "false"); err != nil {
		t.Fatal(err)
	}
	repo.writeCheck(0)

	vr := &result.VerifyResult{Ran: true, Passed: true, Command: checkCmd, Steps: []result.VerifyStep{passedStep(repo.rel)}}
	Recheck(context.Background(), vr, recheckOpts(workDir, nil, nil))

	if s := vr.Steps[0]; !s.RecheckRan || !s.RecheckPassed {
		t.Errorf("step = %+v, want a passing recheck", s)
	}
}

// An edit that keeps a file's size and lands at the same time as the index
// write leaves the file's stat data matching the index. Git then compares
// contents only because the index is no newer than the file, so the snapshot's
// copy of the index has to keep its modification time.
func TestRecheckSeesASameSizeEditAsOldAsTheIndex(t *testing.T) {
	mustGit(t)
	workDir := newWorkDir(t)
	repo, _ := newRepo(t, workDir, "0-acme/api", 1)
	// Chtimes below can't set the change time, so leave it out of the match.
	repo.git("config", "core.trustctime", "false")
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	setTime := func(name string) {
		if err := os.Chtimes(filepath.Join(repo.dir, name), at, at); err != nil {
			t.Fatal(err)
		}
	}
	setTime("check.sh")
	repo.git("add", "-A") // record that time in the index
	setTime(".git/index")
	repo.writeCheck(0) // same size as the committed one
	setTime("check.sh")

	vr := &result.VerifyResult{Ran: true, Passed: true, Steps: []result.VerifyStep{passedStep(repo.rel)}}
	Recheck(context.Background(), vr, recheckOpts(workDir, nil, nil))

	if s := vr.Steps[0]; !s.RecheckRan || !s.RecheckPassed {
		t.Errorf("step = %+v, want a passing recheck: the snapshot missed the edit", s)
	}
}

// The snapshot counts against the budget: a git add -A that is slow (here a
// clean filter over an untracked file) is cut off at the budget's end, not
// left to run into the margin before RUN_DEADLINE.
func TestRecheckBudgetBoundsTheSnapshot(t *testing.T) {
	mustGit(t)
	workDir := newWorkDir(t)
	repo, _ := newRepo(t, workDir, "0-acme/api", 0)
	if _, err := gitOutput(context.Background(), repo.dir, nil, "config", "filter.slow.clean", "sleep 10; cat"); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{".gitattributes": "*.slow filter=slow\n", "data.slow": "x\n"} {
		if err := os.WriteFile(filepath.Join(repo.dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var log bytes.Buffer
	opts := recheckOpts(workDir, &log, nil)
	opts.RunDeadline = time.Now().Add(recheckDeadlineMargin + 500*time.Millisecond)
	vr := &result.VerifyResult{Ran: true, Passed: true, Steps: []result.VerifyStep{passedStep(repo.rel)}}

	start := time.Now()
	Recheck(context.Background(), vr, opts)
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Errorf("recheck took %s; the budget did not bound the snapshot", elapsed)
	}
	if vr.Steps[0].RecheckRan {
		t.Errorf("step = %+v, want no recheck", vr.Steps[0])
	}
	if !strings.Contains(log.String(), "[agentbox] verify: 0-acme/api recheck did not complete (budget exhausted)\n") {
		t.Errorf("log = %q", log.String())
	}
}
