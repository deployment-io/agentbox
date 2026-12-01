package review

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/deployment-io/agentbox/internal/config"
)

// On round 1 of a re-run that continued an open pull request, the base is
// where the Task branch left the base branch, so the main diff also holds
// earlier runs' work. REVIEW_RUN_BASE_COMMITS says where THIS run started, and
// this run's own changes are written beside the main diff as a place to start.

const thisRunIntro = "\n[What this run changed]\n" +
	"This is a re-run of a Task whose branch already had changes. The diff files above cover all of them, from this run and earlier ones.\n"

const thisRunDependencies = "The whole change can also include dependency updates deployment.io made before a run (manifests, lock files and vendored copies). Review them like the rest of the change, but don't report one as out of scope only because the spec doesn't ask for it.\n"

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = orig }()
	fn()
	_ = w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

func headOf(t *testing.T, repo string) string {
	t.Helper()
	out, err := git(repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// rerunWorkspace builds two repositories whose Task branch already carries an
// earlier run's code change in each. It returns the work dir, the branch base
// commits and the commits this run started from.
func rerunWorkspace(t *testing.T) (string, map[string]string, map[string]string) {
	t.Helper()
	workDir := t.TempDir()
	base := map[string]string{}
	start := map[string]string{}
	for _, dir := range []string{"0-acme/api", "1-acme/web"} {
		repo := filepath.Join(workDir, dir)
		base[dir] = initRepo(t, repo)
		write(t, filepath.Join(repo, "earlier.go"), "package main\n\n// earlier-run-change\n")
		run(t, repo, "add", ".")
		run(t, repo, "commit", "-q", "-m", "an earlier run")
		start[dir] = headOf(t, repo)
	}
	return workDir, base, start
}

func rerunConfig(workDir string, base, start map[string]string) *config.Config {
	return &config.Config{
		WorkDir:              workDir,
		ReviewBaseCommits:    base,
		ReviewRunBaseCommits: start,
		ReviewPasses:         []string{PassSecurity, PassCorrectness},
		ReviewRound:          1,
	}
}

func TestBuildWritesThisRunsOwnChangesBesideTheWholeChange(t *testing.T) {
	workDir, base, start := rerunWorkspace(t)
	write(t, filepath.Join(workDir, "0-acme/api", "new.go"), "package main\n\n// this-run-change\n")

	plan, err := Build(rerunConfig(workDir, base, start))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(plan.Diff.Repos) != 2 {
		t.Fatalf("main diff repos = %+v, want both repositories", plan.Diff.Repos)
	}
	all := allText(plan.Diff)
	if strings.Count(all, "earlier-run-change") != 2 || !strings.Contains(all, "this-run-change") {
		t.Errorf("the main diff does not hold the whole change:\n%s", all)
	}
	for _, r := range plan.Diff.Repos {
		if _, err := os.Stat(r.File); err != nil {
			t.Errorf("main diff file %s is gone: %v", r.File, err)
		}
	}

	if plan.ThisRun == nil || len(plan.ThisRun.Repos) != 1 || plan.ThisRun.Repos[0].Dir != "0-acme/api" {
		t.Fatalf("ThisRun = %+v, want only 0-acme/api", plan.ThisRun)
	}
	thisRunDir := filepath.Join(workDir, DirName, ThisRunDirName)
	want := filepath.Join(thisRunDir, "0-acme/api.diff")
	got, err := os.ReadFile(want)
	if err != nil {
		t.Fatalf("this run's diff file: %v", err)
	}
	if !strings.Contains(string(got), "this-run-change") || strings.Contains(string(got), "earlier-run-change") {
		t.Errorf("this run's diff must hold only the new file:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(thisRunDir, "1-acme/web.diff")); !os.IsNotExist(err) {
		t.Error("a diff file was written for a repository this run did not change")
	}
	line := "- repository 0-acme/api: " + want + " (" + strconv.Itoa(len(got)) + " bytes)\n"
	if !strings.Contains(plan.Prompt, line) {
		t.Errorf("the prompt does not list this run's diff file as %q:\n%s", line, plan.Prompt)
	}

	if err := Cleanup(workDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(workDir, DirName)); !os.IsNotExist(err) {
		t.Error("Cleanup left the diff directory behind")
	}
}

func TestBuildCarriesOnWithoutThisRunWhenTheStartCommitIsUnknown(t *testing.T) {
	workDir, base, start := rerunWorkspace(t)
	write(t, filepath.Join(workDir, "0-acme/api", "new.go"), "package main\n\n// this-run-change\n")

	without, err := Build(rerunConfig(workDir, base, nil))
	if err != nil {
		t.Fatalf("Build without the variable: %v", err)
	}

	start["1-acme/web"] = "0123456789abcdef0123456789abcdef01234567"
	var plan Plan
	stderr := captureStderr(t, func() { plan, err = Build(rerunConfig(workDir, base, start)) })
	if err != nil {
		t.Fatalf("an unknown starting commit must not fail the round: %v", err)
	}
	if !strings.Contains(stderr, "warning: review: not pointing the reviewer at this run's own changes") {
		t.Errorf("stderr = %q, want a warning", stderr)
	}
	if plan.ThisRun != nil {
		t.Errorf("ThisRun = %+v, want nil", plan.ThisRun)
	}
	if _, err := os.Stat(filepath.Join(workDir, DirName, ThisRunDirName)); !os.IsNotExist(err) {
		t.Error("the this-run directory was left behind after a failure")
	}
	if strings.Contains(plan.Prompt, "[What this run changed]") {
		t.Error("the prompt carries the new section although this run's changes were not computed")
	}
	if plan.Prompt != without.Prompt || !equalStrings(plan.Passes, without.Passes) || allText(plan.Diff) != allText(without.Diff) {
		t.Error("a failed this-run diff changed the main diff, the passes or the prompt")
	}
	for _, r := range plan.Diff.Repos {
		if _, err := os.Stat(r.File); err != nil {
			t.Errorf("main diff file %s is gone: %v", r.File, err)
		}
	}
}

func TestBuildStillFailsOnAnUnknownBaseCommit(t *testing.T) {
	workDir, base, start := rerunWorkspace(t)
	base["1-acme/web"] = "0123456789abcdef0123456789abcdef01234567"
	if _, err := Build(rerunConfig(workDir, base, start)); err == nil {
		t.Fatal("Build succeeded against a base commit the clone does not have")
	}
}

// Passes are chosen from the whole change, not this run's part of it: an
// earlier code change followed by a documentation-only run is still a code
// change.
func TestBuildChoosesPassesFromTheWholeChange(t *testing.T) {
	workDir, base, start := rerunWorkspace(t)
	write(t, filepath.Join(workDir, "0-acme/api", "README.md"), "# docs only\n")

	plan, err := Build(rerunConfig(workDir, base, start))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if !equalStrings(plan.Passes, []string{PassSecurity, PassCorrectness}) {
		t.Errorf("passes = %v, want security and correctness", plan.Passes)
	}
	if plan.ThisRun == nil || len(plan.ThisRun.Repos) != 1 {
		t.Errorf("ThisRun = %+v, want the documentation change", plan.ThisRun)
	}
}

func TestPromptCarriesWhatThisRunChanged(t *testing.T) {
	cfg := reviewConfig(t, []config.ReviewOpenFinding{openFinding})
	cfg.ReviewRound = 1
	apiFile := filepath.Join(cfg.WorkDir, DirName, ThisRunDirName, "0-acme/api.diff")
	webFile := filepath.Join(cfg.WorkDir, DirName, ThisRunDirName, "1-acme/web.diff")
	plan := Plan{
		Passes: []string{PassSecurity},
		Diff:   Diff{Repos: []RepoDiff{{Dir: "0-acme/api", Base: "abc", Paths: []string{"a.go"}, Text: "x", File: "/main.diff"}}},
		ThisRun: &Diff{Repos: []RepoDiff{
			{Dir: "0-acme/api", Text: "abc", File: apiFile},
			{Dir: "1-acme/web", Text: "0123456789", File: webFile},
		}},
	}
	prompt := buildPrompt(cfg, plan)

	want := thisRunIntro +
		"This run's own changes, and nothing else, are in the files below. Read them FIRST, in full, and look for anything they broke or introduced. Then run the passes over the whole change as usual: these files are where to start, not a replacement for the full diff.\n" +
		"- repository 0-acme/api: " + apiFile + " (3 bytes)\n" +
		"- repository 1-acme/web: " + webFile + " (10 bytes)\n" +
		"Repositories not listed here were not changed by this run.\n" +
		thisRunDependencies
	section := strings.Index(prompt, want)
	if section < 0 {
		t.Fatalf("the prompt does not carry the section as specified:\n%s", prompt)
	}
	list := strings.Index(prompt, "- repository 0-acme/api (against abc)")
	previous := strings.Index(prompt, "[Previously reported issues — check each one]")
	if !(list >= 0 && list < section && section < previous) {
		t.Errorf("section at %d is not between the repository list (%d) and the previous issues (%d)", section, list, previous)
	}
	if !strings.Contains(prompt, "The complete diff of each repository against its base commit (the commit named beside it below) has been written to a file under ") {
		t.Error("the prompt does not describe the base as the commit named beside each repository")
	}
}

func TestPromptSaysWhenThisRunChangedNothing(t *testing.T) {
	cfg := reviewConfig(t, nil)
	cfg.ReviewRound = 1
	prompt := buildPrompt(cfg, Plan{Passes: []string{PassSecurity}, ThisRun: &Diff{}})

	want := thisRunIntro +
		"This run changed no files. Run the passes over the whole change as usual.\n" +
		thisRunDependencies
	if !strings.Contains(prompt, want) {
		t.Fatalf("the prompt does not carry the no-change section as specified:\n%s", prompt)
	}
	if strings.Contains(prompt, "Repositories not listed here") {
		t.Error("the no-change section lists repositories")
	}
}

func TestPromptHasNoThisRunSectionWithoutTheVariableOrAfterRoundOne(t *testing.T) {
	cfg := reviewConfig(t, nil)
	cfg.ReviewRound = 1
	if strings.Contains(buildPrompt(cfg, Plan{Passes: []string{PassSecurity}}), "[What this run changed]") {
		t.Error("round 1 without this run's changes carries the section")
	}

	path := filepath.Join(cfg.WorkDir, ".review-fix", "0-acme__api.diff")
	write(t, path, "abc")
	cfg.ReviewRound = 2
	cfg.ReviewFixDiffs = map[string]string{"0-acme/api": path}
	prompt := buildPrompt(cfg, Plan{Passes: []string{PassSecurity}, ThisRun: &Diff{}})
	if strings.Contains(prompt, "[What this run changed]") {
		t.Error("round 2 carries the this-run section")
	}
	if !strings.Contains(prompt, "[What the last fix changed]") {
		t.Error("round 2 lost its last-fix section")
	}
}

func TestBuildIgnoresRunBaseCommitsAfterRoundOne(t *testing.T) {
	workDir, base, start := rerunWorkspace(t)
	write(t, filepath.Join(workDir, "0-acme/api", "new.go"), "package main\n")
	cfg := rerunConfig(workDir, base, start)
	cfg.ReviewRound = 2
	plan, err := Build(cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if plan.ThisRun != nil {
		t.Errorf("ThisRun = %+v on round 2, want nil", plan.ThisRun)
	}
	if _, err := os.Stat(filepath.Join(workDir, DirName, ThisRunDirName)); !os.IsNotExist(err) {
		t.Error("this run's changes were written on round 2")
	}
}
