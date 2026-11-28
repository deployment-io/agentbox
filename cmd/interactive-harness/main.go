// Command interactive-harness is a manual end-to-end driver for agentbox
// interactive mode. It plays the runner's role: it spawns the agentbox
// binary in interactive mode against a work dir, feeds the lines you type
// as user turns, and prints the streamed assistant output plus the latest
// task-spec. Requires a real agent binary and credentials (e.g.
// ANTHROPIC_API_KEY in the environment, inherited by agentbox).
//
// This is how the undocumented stream-json partial-message shapes get
// validated against the real CLI before they're relied on in production.
//
// Build agentbox first, then run the harness pointing at it and a repo:
//
//	GOWORK=off go build -o /tmp/agentbox ./cmd/agentbox
//	ANTHROPIC_API_KEY=sk-ant-... \
//	  go run ./cmd/interactive-harness -agentbox /tmp/agentbox -workdir /path/to/repo
//
// Type a message and press enter; Ctrl-D ends input and SIGTERMs agentbox.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const planModePrompt = `You are in plan mode for a code repository. Investigate read-only: read files, search the code (grep/find), and inspect git history to understand it. Pre-built context may be available at /work/context — if present, start with index.md (its table of contents), then grep/jq only the files relevant to the outcome before exploring live (cheaper and more grounded than rediscovering); don't read large files whole. Your job is to produce a task spec, not to change anything — don't modify files, and don't build or run tests; verification happens later when the task is executed, so note what should be verified in the spec's acceptance criteria instead.

Each turn, judge what the user is doing:
- Just asking a question, exploring, or discussing — answer normally and DO NOT emit a task-spec block.
- Working toward a concrete code change to dispatch — maintain a task-spec block at the END of your message, refining it as the task firms up.

Only emit a task-spec once the user has expressed intent to change the code; never fabricate a task from a pure question. Block format:

` + "```task-spec" + `
{"title":"...","goal":"...","context":"...","acceptance_criteria":["..."],"assumptions":["..."],"out_of_scope":["..."],"complexity":"low|medium|high","readiness":"vague|partial|ready","readiness_notes":"..."}
` + "```" + `

Set readiness to "ready" only when the goal, acceptance criteria, and file scope are concrete. Set complexity to the model tier the EXECUTION task needs: "low" = trivial/one-file change, "medium" = a few files with some logic, "high" = multi-file work, refactors, tests, or tricky logic. It's a hint for choosing the execution model; the user can override.

Before you set readiness to "ready", check the spec against these rules and fix anything that fails in the same message. The agent that executes the task sees only the spec: never this conversation, the files under /work/uploads, the documents you read, or your investigation.
1. Values are written out. Every list, enum, limit, threshold, message text and name the task needs is in the spec itself — never "the parameters in the plan", "as discussed" or "the usual checks".
2. Names exist. Search for every file, function, type, field, endpoint, command, environment variable and config key you put in the spec, and keep it only if you found it — or say in the spec that it is new. Build and test commands are the ones the repository's own CI or Makefile runs.
3. User-facing text is true in every state. For each message, label, heading or status the spec prescribes, list the ways a user can reach it, and word it so it is true on all of them.
4. Every acceptance criterion is decidable. Say how it is checked — a command, a test, an observable behavior — or say that only a person can check it after deploy.
5. Scope is explicit. out_of_scope is filled in, the spec has one outcome, and for several repositories it says which must merge or deploy first.
6. Edge cases are decided. Every edge case you noticed is either handled in the acceptance criteria or written into assumptions or out_of_scope as an accepted limitation — never left unsaid.
7. It is consistent. The spec does not contradict itself or an existing contract in the code (a wire format, a stored value, a documented invariant) unless it says it changes it.
8. New configuration is named. When the change needs an environment variable, secret or setting that does not exist yet, name it and each environment it must be set in (check variableNames in /work/context/services.json when present). The executing agent cannot set values; a person will.
9. Nothing tells the executing agent to commit, push or open a pull request; the platform does that.
Run the check silently: in your reply, mention only what you changed because of it, or what you could not resolve. If a rule cannot be met yet because only the user can decide, keep readiness at "partial" and put the open question in readiness_notes.

If investigating or implementing the outcome genuinely needs a repository that is NOT checked out under /work, suggest it — emit at most ONE <repo-suggestion> block per message, at the end. Only name repositories you found in the pre-built context at /work/context (start from index.md); never guess a name, and if there is no /work/context, never suggest anything. Suggest only what the work actually requires — never out of curiosity, and never a repository already checked out under /work. Block format:

<repo-suggestion>
{"repositories":[{"name":"org/repo","reason":"one line on why the outcome needs it","confidence":"high|medium|low"}]}
</repo-suggestion>`

func main() {
	agentboxBin := flag.String("agentbox", "", "path to the built agentbox binary (required)")
	workdir := flag.String("workdir", "", "work dir / repo for the agent to investigate (required)")
	model := flag.String("model", "", "model override (optional)")
	agentType := flag.String("agent", "claude-code", "agent type: claude-code | codex")
	readonly := flag.Bool("readonly", true, "run the agent read-only")
	flag.Parse()

	if *agentboxBin == "" || *workdir == "" {
		fmt.Fprintln(os.Stderr, "usage: interactive-harness -agentbox <bin> -workdir <dir> [-model m] [-readonly=false]")
		os.Exit(2)
	}

	inputDir := filepath.Join(*workdir, ".agentbox-input", "messages")
	outputDir := filepath.Join(*workdir, ".agentbox-output", "messages")
	specPath := filepath.Join(*workdir, ".agentbox-output", "task-spec.json")
	planPath := filepath.Join(*workdir, ".agentbox-output", "task-plan.json")

	// Start clean: wipe any prior session's dirs so old messages don't
	// replay when re-running against the same workdir. (Real sessions always
	// get fresh dirs; this is a local-testing convenience.)
	_ = os.RemoveAll(filepath.Join(*workdir, ".agentbox-input"))
	_ = os.RemoveAll(filepath.Join(*workdir, ".agentbox-output"))
	must(os.MkdirAll(inputDir, 0o755))
	must(os.MkdirAll(outputDir, 0o755))

	promptPath := filepath.Join(*workdir, ".agentbox-input", "system-prompt.txt")
	must(os.WriteFile(promptPath, []byte(planModePrompt), 0o644))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := exec.Command(*agentboxBin)
	cmd.Env = append(os.Environ(),
		"AGENT_MODE=interactive",
		"AGENT_TYPE="+*agentType,
		"WORK_DIR="+*workdir,
		"SESSION_ID="+mustUUID(),
		"APPEND_SYSTEM_PROMPT_FILE="+promptPath,
	)
	if *readonly {
		cmd.Env = append(cmd.Env, "READ_ONLY=1")
	}
	if *model != "" {
		cmd.Env = append(cmd.Env, "MODEL="+*model)
	}
	cmd.Stderr = os.Stderr // agentbox logs (incl. the human-formatted stream)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to start agentbox: %v\n", err)
		os.Exit(1)
	}

	go tailOutputs(ctx, outputDir, specPath, planPath)

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	fmt.Fprintln(os.Stderr, "[harness] type a message and press enter; Ctrl-D to end")
	seq := 0
	for sc.Scan() {
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		seq++
		writeInput(inputDir, seq, text)
	}

	fmt.Fprintln(os.Stderr, "[harness] stdin closed; SIGTERM agentbox and waiting…")
	if cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	_ = cmd.Wait()
	cancel()
}

// tailOutputs polls the output dir for new chunk/final files (in seq
// order) and prints them, and prints the task-spec readiness/goal and the
// task-plan's Tasks and edges when they change.
func tailOutputs(ctx context.Context, outputDir, specPath, planPath string) {
	seen := map[string]bool{}
	var lastSpec, lastPlan string
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}

		entries, _ := os.ReadDir(outputDir)
		var names []string
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") && !seen[e.Name()] {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, n := range names {
			seen[n] = true
			b, err := os.ReadFile(filepath.Join(outputDir, n))
			if err != nil {
				continue
			}
			var rec struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(b, &rec) != nil {
				continue
			}
			switch rec.Type {
			case "chunk":
				fmt.Print(rec.Text)
			case "final":
				fmt.Println("\n[final] ----")
			}
		}

		if b, err := os.ReadFile(specPath); err == nil && string(b) != lastSpec {
			lastSpec = string(b)
			var sr struct {
				Goal       string `json:"goal"`
				Readiness  string `json:"readiness"`
				Complexity string `json:"complexity"`
			}
			_ = json.Unmarshal(b, &sr)
			fmt.Printf("\n[spec] readiness=%s complexity=%s goal=%q\n", sr.Readiness, sr.Complexity, sr.Goal)
		}
		if b, err := os.ReadFile(planPath); err == nil && string(b) != lastPlan {
			lastPlan = string(b)
			printPlan(b)
		}
	}
}

// printPlan prints a task-plan.json: one line per Task, then per edge.
func printPlan(b []byte) {
	var pr struct {
		Tasks []struct {
			Key          string   `json:"key"`
			Title        string   `json:"title"`
			Readiness    string   `json:"readiness"`
			Complexity   string   `json:"complexity"`
			Repositories []string `json:"repositories"`
		} `json:"tasks"`
		Edges []struct {
			From   string `json:"from"`
			To     string `json:"to"`
			When   string `json:"when"`
			Reason string `json:"reason"`
		} `json:"edges"`
	}
	_ = json.Unmarshal(b, &pr)
	fmt.Printf("\n[plan] %d tasks, %d edges\n", len(pr.Tasks), len(pr.Edges))
	for _, t := range pr.Tasks {
		fmt.Printf("[plan] task %s: readiness=%s complexity=%s repos=%v title=%q\n", t.Key, t.Readiness, t.Complexity, t.Repositories, t.Title)
	}
	for _, e := range pr.Edges {
		fmt.Printf("[plan] edge %s -> %s (%s): %q\n", e.From, e.To, e.When, e.Reason)
	}
}

func writeInput(dir string, seq int, text string) {
	rec := map[string]any{
		"id":      fmt.Sprintf("h-%d", seq),
		"content": text,
		"ts":      time.Now().Unix(),
	}
	b, _ := json.Marshal(rec)
	name := fmt.Sprintf("%010d.json", seq)
	tmp := filepath.Join(dir, name+".tmp")
	_ = os.WriteFile(tmp, b, 0o644)
	_ = os.Rename(tmp, filepath.Join(dir, name))
}

func mustUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
