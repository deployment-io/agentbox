package verify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/deployment-io/agentbox/internal/result"
)

// recheckBudget bounds ALL rechecks in a run, before RUN_DEADLINE shortens it
// further.
const recheckBudget = 15 * time.Minute

// recheckDeadlineMargin is kept free before RUN_DEADLINE so agentbox still
// has time to write result.json after the last recheck.
const recheckDeadlineMargin = 3 * time.Minute

// snapshotMessage is the message of the unreferenced commit a recheck runs on.
const snapshotMessage = "agentbox verify recheck"

// snapshotIdentity is the author and committer of that commit, so creating it
// never depends on the repository's or the container's git identity.
var snapshotIdentity = []string{
	"GIT_AUTHOR_NAME=agentbox",
	"GIT_AUTHOR_EMAIL=agentbox@localhost",
	"GIT_COMMITTER_NAME=agentbox",
	"GIT_COMMITTER_EMAIL=agentbox@localhost",
}

// Recheck reruns every PASSING step of vr on a snapshot of the final code —
// the working tree as the implementer left it — and records the outcome on
// the step's recheck fields, so a reported pass is no longer only the
// implementer's claim.
//
// It never changes Passed, PreExisting or the rollup: the recheck is evidence
// for the reviewer, not an input to the runner's commit gate. Nor does it
// touch the repository's working tree, index, HEAD, refs or stash; the runner
// commits from that tree afterwards. The only lasting write is the snapshot's
// objects in the object store.
//
// Runs nothing without a RunDeadline in the future. The budget ends at the
// earlier of now + recheckBudget and RunDeadline − recheckDeadlineMargin.
// Honours ctx the way Annotate does.
func Recheck(ctx context.Context, vr *result.VerifyResult, opts Options) {
	if vr == nil {
		return
	}
	// Agent-authored JSON can carry these already; they are agentbox's to
	// state. Annotate has cleared them too, but Recheck must not depend on
	// having been called after it.
	clearRecheckClaims(vr)
	if !vr.Ran {
		return
	}

	var synthesised []result.VerifyStep
	if len(vr.Steps) == 0 && vr.Passed {
		// A single-repo run reports the rollup alone; that rollup is the one
		// repository's step, exactly as it is for a failure in Annotate.
		step, ok := soleRepoStep(vr, opts)
		if !ok {
			return
		}
		synthesised = []result.VerifyStep{step}
	}
	if len(synthesised) == 0 && len(passedStepIndexes(vr.Steps)) == 0 {
		return
	}

	opts = opts.withDefaults()
	now := time.Now()
	if opts.RunDeadline.IsZero() || !opts.RunDeadline.After(now) {
		opts.logf("verify: recheck skipped: no RUN_DEADLINE")
		return
	}
	deadline := now.Add(recheckBudget)
	if limit := opts.RunDeadline.Add(-recheckDeadlineMargin); limit.Before(deadline) {
		deadline = limit
	}

	if synthesised != nil {
		vr.Steps = synthesised
	}
	for _, i := range passedStepIndexes(vr.Steps) {
		opts.recheckOne(ctx, &vr.Steps[i], deadline)
	}
}

// recheckOne snapshots the step's repository and reruns its command there,
// writing the outcome onto the step.
func (o Options) recheckOne(ctx context.Context, step *result.VerifyStep, deadline time.Time) {
	label := step.Repo
	if label == "" {
		label = "(unnamed repo)"
	}
	o.logf("verify: %s passed; rechecking on the final code", label)

	ran, passed, tail, err := o.recheckRun(ctx, step, deadline)
	step.RecheckRan = ran
	step.RecheckPassed = passed
	if ran && !passed {
		step.RecheckTail = tail
	}
	switch {
	case !ran:
		o.logf("verify: %s recheck did not complete (%v)", label, err)
	case passed:
		o.logf("verify: %s recheck passed", label)
	default:
		o.logf("verify: %s recheck FAILED", label)
	}
}

func (o Options) recheckRun(ctx context.Context, step *result.VerifyStep, deadline time.Time) (ran, passed bool, tail string, err error) {
	// Checked here as well as in run: a step that cannot start should not
	// first spend time writing a snapshot nobody will run.
	if err := ctx.Err(); err != nil {
		return false, false, "", err
	}
	if !time.Now().Before(deadline) {
		return false, false, "", errBudgetExhausted
	}
	if strings.TrimSpace(step.Command) == "" {
		return false, false, "", errors.New("step names no command")
	}
	repoDir, err := resolveRepoDir(o.WorkDir, step.Repo)
	if err != nil {
		return false, false, "", err
	}
	// The snapshot (git add -A over a large untracked set) counts against
	// the budget, like the command it is for.
	snapCtx, cancel := context.WithDeadline(ctx, deadline)
	sha, err := o.snapshotCommit(snapCtx, repoDir)
	cancel()
	if err != nil {
		return false, false, "", budgetErr(ctx, snapCtx, err)
	}
	return o.run(ctx, repoDir, sha, step.Command, deadline)
}

// snapshotCommit records repoDir's working tree — tracked changes, deletions
// and untracked files git does not ignore — as an unreferenced commit, and
// returns it. It works on a COPY of the index, so the repository's own
// index, HEAD, refs and stash are left exactly as they were.
func (o Options) snapshotCommit(ctx context.Context, repoDir string) (string, error) {
	indexPath, err := gitOutput(ctx, repoDir, nil, "rev-parse", "--git-path", "index")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(indexPath) {
		indexPath = filepath.Join(repoDir, indexPath)
	}

	base := filepath.Join(filepath.Clean(o.WorkDir), tmpDirRel)
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", fmt.Errorf("create recheck scratch dir: %w", err)
	}
	dir, err := os.MkdirTemp(base, "verify-recheck-")
	if err != nil {
		return "", fmt.Errorf("create recheck scratch dir: %w", err)
	}
	defer os.RemoveAll(dir)
	tmpIndex := filepath.Join(dir, "index")
	if err := copyFile(indexPath, tmpIndex); err != nil && !errors.Is(err, os.ErrNotExist) {
		// A repository with no index yet (nothing ever staged) snapshots
		// from an empty one, which git creates at the path on its own.
		return "", fmt.Errorf("copy index: %w", err)
	}

	env := append([]string{"GIT_INDEX_FILE=" + tmpIndex}, snapshotIdentity...)
	if _, err := gitOutput(ctx, repoDir, env, "add", "-A"); err != nil {
		return "", err
	}
	tree, err := gitOutput(ctx, repoDir, env, "write-tree")
	if err != nil {
		return "", err
	}
	return gitOutput(ctx, repoDir, env, "commit-tree", "--no-gpg-sign", tree, "-m", snapshotMessage)
}

// gitOutput runs git in repoDir with extra env on top of the inherited one
// and returns its trimmed stdout; stderr is folded into the error.
func gitOutput(ctx context.Context, repoDir string, env []string, args ...string) (string, error) {
	full := append([]string{"-C", repoDir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// git can run children of its own (a clean filter during add); kill the
	// whole group so cancellation is prompt, as run does for the command.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = killGrace
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// copyFile copies src to dst, keeping its modification time. Git needs that on
// an index: an entry whose file is at least as new as the index is compared by
// content, not trusted on its size and times. A copy stamped "now" loses that,
// and git add can miss an edit made just after the index was written.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

// passedStepIndexes returns the indexes of steps that passed — the only ones
// a recheck has a claim to check.
func passedStepIndexes(steps []result.VerifyStep) []int {
	var out []int
	for i := range steps {
		if steps[i].Passed {
			out = append(out, i)
		}
	}
	return out
}
