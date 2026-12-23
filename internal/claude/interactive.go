package claude

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/deployment-io/agentbox/internal/agent"
	"github.com/deployment-io/agentbox/internal/config"
)

// readOnlyAllowedTools is the tool + Bash sub-command allowlist for
// read-only investigation sessions AND for review runs. In headless (-p)
// mode WITHOUT --dangerously-skip-permissions, a tool call that matches
// nothing here is denied outright (there is no human to prompt), which is
// exactly the read-only behavior we want. The space before `*` enforces a
// word boundary, so "Bash(git log *)" matches `git log --oneline` but not a
// command merely starting with "git log"-something.
//
// This is the safety floor; the system prompt is the policy ceiling.
// Extend deliberately — every entry must be side-effect free.
var readOnlyAllowedTools = []string{
	"Read",
	"Grep",
	"Glob",
	"Bash(rg *)",
	"Bash(grep *)",
	"Bash(git log *)",
	"Bash(git diff *)",
	"Bash(git show *)",
	"Bash(git status *)",
	"Bash(git blame *)",
	// A session's working directory is /work, not a repository, and both
	// `cd <repo> && git …` and `git -C <repo> …` are refused there, so the
	// git entries above never match in a session. repo-git runs log, diff,
	// show, blame and status on a repository under the work directory with
	// nothing that writes a file, runs a program or uses the network
	// (internal/repogit).
	"Bash(agentbox repo-git *)",
	"Bash(ls *)",
	"Bash(cat *)",
	// jq is how a session reads the pre-built context under /work/context,
	// whose files are JSON — the session prompt asks for exactly that and the
	// image ships jq, so without this entry every such call is a denial. It
	// reads a file and prints to stdout; it has no way to write one, so it
	// adds no exposure "Bash(cat *)" does not already have.
	"Bash(jq *)",
	"Bash(head *)",
	"Bash(tail *)",
	"Bash(find *)",
	"Bash(wc *)",
	"Bash(tree *)",
}

// reviewAllowedTools is the allowlist a REVIEW run is held to.
//
// Without verified read-only mounts it is exactly readOnlyAllowedTools, and a
// `go build` is denied like anything else not on it.
//
// With them, every read-only `Bash(...)` pattern collapses into a plain `Bash`,
// so the reviewer can run the repository's build and tests. Two facts make
// that safe, and BOTH are required. The runner mounted every repository
// read-only, and agent.verifyReadOnlyMounts already tried a real write in each
// one and did not get it — so a command that tries to edit the change under
// review fails in the kernel, which no allowlist pattern could promise anyway
// (`Bash(cat *)` never stopped `cat x > y`). And a Codex reviewer on the same
// mounts already runs unrestricted, so this only removes an inconsistency that
// cost a Claude reviewer its turns: it retried `go build` into permission
// denials while the Codex reviewer beside it ran the suite and reported the
// result.
//
// The non-Bash entries are the point of what stays. Read, Grep and Glob are
// kept and Edit, Write and NotebookEdit are still absent, so the reviewer has
// no first-class editing tool however the mounts are configured, and BuildArgs
// still wires no MCP server. What is relaxed is the SHELL, which the mounts
// govern; what is not relaxed is the tool surface, which they do not.
func reviewAllowedTools(readOnlyMounts bool) []string {
	if !readOnlyMounts {
		return readOnlyAllowedTools
	}
	out := make([]string, 0, len(readOnlyAllowedTools))
	bash := false
	for _, tool := range readOnlyAllowedTools {
		if !strings.HasPrefix(tool, "Bash(") {
			out = append(out, tool)
			continue
		}
		if !bash {
			bash = true
			out = append(out, "Bash")
		}
	}
	if !bash {
		out = append(out, "Bash")
	}
	return out
}

// allowedToolsArgs renders an allowlist as --allowedTools and ONE
// comma-joined value. Claude Code's changelog says that since 2.1.333 it stops
// the launch on some lists given as several values, and to put the list in one
// value. Today's lists still start either way (checked on 2.1.283 and
// 2.1.355), so this is a precaution. Claude Code splits the value on commas
// and spaces outside parentheses, so a pattern containing spaces
// ("Bash(git log *)") stays whole; an entry must not contain a comma or an
// unclosed parenthesis, which would swallow the entries after it.
func allowedToolsArgs(tools []string) []string {
	return []string{"--allowedTools", strings.Join(tools, ",")}
}

// readOnlyGitPrompt is appended to a read-only session's system prompt: how
// to run git there, since a plain git command is refused.
const readOnlyGitPrompt = "Git: a plain git command is refused here (your working directory isn't a repository, and changing into one before git needs an approval nobody can give). Run git through `agentbox repo-git <repository directory> <log|diff|show|blame|status> [arguments]`, where the repository directory is the directory under your working directory that holds the repository (e.g. `agentbox repo-git 0-deployment-io/agentbox log --oneline -20`). Compare with a base branch as origin/<branch> (e.g. `diff --stat origin/main...HEAD`). It reads only what is already checked out: no fetch, no network. Never ask the person to approve a command — they can't, and a refused command stays refused; work with what you can run."

// BuildInteractiveArgs builds the argv for a long-lived bidirectional
// session: user turns arrive as line-delimited stream-json on stdin and
// the agent emits its events (including token-level partials) as
// stream-json on stdout. --verbose is required for stream-json with -p.
func (d *Driver) BuildInteractiveArgs(cfg *config.Config) []string {
	args := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--include-partial-messages",
		"--verbose",
	}
	if cfg.SessionID != "" {
		args = append(args, "--session-id", cfg.SessionID)
	}
	appendPrompt := cfg.AppendSystemPrompt
	if cfg.ReadOnly {
		if appendPrompt != "" {
			appendPrompt += "\n\n"
		}
		appendPrompt += readOnlyGitPrompt
	}
	if appendPrompt != "" {
		args = append(args, "--append-system-prompt", appendPrompt)
	}
	if cfg.MaxBudgetUSD != "" {
		args = append(args, "--max-budget-usd", cfg.MaxBudgetUSD)
	}
	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	if cfg.ReadOnly {
		// Whitelist only; deliberately NO --dangerously-skip-permissions,
		// which would bypass the allowlist and defeat read-only safety.
		// Appended last: --allowedTools is variadic, so it consumes every
		// following token until end-of-args.
		args = append(args, allowedToolsArgs(readOnlyAllowedTools)...)
	} else {
		// Non-read-only interactive sessions still skip the interactive
		// permission prompts — there is no human at the CLI to answer them.
		args = append(args, "--dangerously-skip-permissions")
	}
	return args
}

// encodeUserMessage renders one user turn as the stream-json stdin envelope
// Claude Code reads under --input-format stream-json, with a trailing
// newline so it is a complete line. Shape:
//
//	{"type":"user","message":{"role":"user","content":"..."}}
//
// A turn carrying images uses the Messages API's other content shape — an
// array of blocks, the text first, then one base64 image block each:
//
//	{"type":"user","message":{"role":"user","content":[
//	  {"type":"text","text":"..."},
//	  {"type":"image","source":{"type":"base64","media_type":"image/png","data":"..."}}]}}
//
// A turn with no images encodes as the plain string, byte-for-byte as it did
// before images existed. json.Marshal escapes the user text, so arbitrary
// content (quotes, newlines, control characters) is safe to embed. Passed to
// agent.PumpTextStdin by RunSession.
func (d *Driver) encodeUserMessage(msg agent.UserMessage) ([]byte, error) {
	var env userEnvelope
	env.Type = "user"
	env.Message.Role = "user"
	if len(msg.Images) == 0 {
		env.Message.Content = msg.Text
	} else {
		blocks, note := imageBlocks(msg.Images)
		text := msg.Text
		if note != "" {
			text += "\n\n" + note
		}
		env.Message.Content = append([]userContentBlock{{Type: "text", Text: text}}, blocks...)
	}
	b, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("encode user message: %w", err)
	}
	return append(b, '\n'), nil
}

// imageBlocks reads each image off disk and renders it as a base64 content
// block. An unreadable image is reported to the user as a note appended to the
// turn's text rather than failing the turn: the message itself is what the user
// is waiting on, and an agent told an image is missing can ask for it again —
// an agent that never gets the turn cannot.
func imageBlocks(images []agent.UserImage) (blocks []userContentBlock, note string) {
	var missing []string
	for _, img := range images {
		data, err := os.ReadFile(img.Path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[agentbox] cannot read attached image %s: %v\n", img.Path, err)
			missing = append(missing, img.Path)
			continue
		}
		blocks = append(blocks, userContentBlock{
			Type: "image",
			Source: &userImageSource{
				Type:      "base64",
				MediaType: img.MediaType,
				Data:      base64.StdEncoding.EncodeToString(data),
			},
		})
	}
	if len(missing) > 0 {
		note = "(note: an attached image could not be loaded: " + strings.Join(missing, ", ") + ")"
	}
	return blocks, note
}

// userEnvelope's Content is `any` so one struct covers both content shapes the
// Messages API accepts: a plain string, or an array of blocks.
type userEnvelope struct {
	Type    string `json:"type"`
	Message struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"message"`
}

type userContentBlock struct {
	Type   string           `json:"type"`
	Text   string           `json:"text,omitempty"`
	Source *userImageSource `json:"source,omitempty"`
}

type userImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}
