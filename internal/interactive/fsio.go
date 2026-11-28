// Package interactive provides a filesystem-backed agent.InteractiveIO:
// the runner-facing side of an interactive session. User turns arrive as
// JSON files the runner drops into an input directory; the agent's
// streamed output, the latest task-spec, and a liveness heartbeat are
// written back as JSON files the runner watches.
//
// Directory layout under the work dir:
//
//	.agentbox-input/messages/<name>.json    user turns (consumed in name order)
//	.agentbox-output/messages/<seq>.json    assistant chunks + finals (seq order)
//	.agentbox-output/task-spec.json         latest extracted spec (overwritten)
//	.agentbox-output/task-plan.json         latest extracted plan (overwritten)
//	.agentbox-output/repo-suggestion.json   latest repo suggestion (overwritten)
//	.agentbox-output/heartbeat.json         latest liveness snapshot (overwritten)
//
// At most one of task-spec.json and task-plan.json exists: writing one
// removes the other, so the file present is what the agent wrote last.
//
// Both sides write atomically (temp file + rename) so the reader never
// observes a partial file.
package interactive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/deployment-io/agentbox/internal/agent"
)

// Compile-time check that FSIO satisfies the full duplex interface.
var _ agent.InteractiveIO = (*FSIO)(nil)

const defaultPollInterval = 500 * time.Millisecond

// FSIO is the filesystem implementation of agent.InteractiveIO.
type FSIO struct {
	inputDir       string
	outputDir      string
	specPath       string
	planPath       string
	suggestionPath string
	hbPath         string
	poll           time.Duration
	seq            atomic.Int64
}

// New creates the input/output directories under workDir and returns an
// FSIO ready to drive a session.
func New(workDir string) (*FSIO, error) {
	outBase := filepath.Join(workDir, ".agentbox-output")
	f := &FSIO{
		inputDir:       filepath.Join(workDir, ".agentbox-input", "messages"),
		outputDir:      filepath.Join(outBase, "messages"),
		specPath:       filepath.Join(outBase, "task-spec.json"),
		planPath:       filepath.Join(outBase, "task-plan.json"),
		suggestionPath: filepath.Join(outBase, "repo-suggestion.json"),
		hbPath:         filepath.Join(outBase, "heartbeat.json"),
		poll:           defaultPollInterval,
	}
	if err := os.MkdirAll(f.inputDir, 0o755); err != nil {
		return nil, fmt.Errorf("create input dir: %w", err)
	}
	if err := os.MkdirAll(f.outputDir, 0o755); err != nil {
		return nil, fmt.Errorf("create output dir: %w", err)
	}
	return f, nil
}

type inputMessage struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	Ts      int64  `json:"ts"`
	// Images is additive: a record written by a consumer that predates image
	// attachments simply has no "images" key and parses exactly as before.
	// Paths are in-container and point at files the consumer wrote before the
	// record, so they are readable by the time the turn is consumed.
	Images []inputImage `json:"images,omitempty"`
}

type inputImage struct {
	Path      string `json:"path"`
	MediaType string `json:"mediaType"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

// NextUserMessage returns the oldest pending input file (by filename),
// consuming it, or blocks polling until one appears or ctx is cancelled.
func (f *FSIO) NextUserMessage(ctx context.Context) (agent.UserMessage, error) {
	ticker := time.NewTicker(f.poll)
	defer ticker.Stop()
	for {
		if msg, ok, err := f.takeOldestInput(); err != nil {
			return agent.UserMessage{}, err
		} else if ok {
			return msg, nil
		}
		select {
		case <-ctx.Done():
			return agent.UserMessage{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

// takeOldestInput reads, consumes, and returns the lexically-first input
// file. ok=false means the directory is currently empty.
func (f *FSIO) takeOldestInput() (agent.UserMessage, bool, error) {
	entries, err := os.ReadDir(f.inputDir)
	if err != nil {
		if os.IsNotExist(err) {
			return agent.UserMessage{}, false, nil
		}
		return agent.UserMessage{}, false, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		path := filepath.Join(f.inputDir, name)
		b, err := os.ReadFile(path)
		if err != nil {
			continue // transient (e.g. removed concurrently); try next poll
		}
		var in inputMessage
		if jsonErr := json.Unmarshal(b, &in); jsonErr != nil {
			// The runner writes atomically, so a present .json is complete;
			// a parse failure is genuine corruption — drop it and continue.
			_ = os.Remove(path)
			fmt.Fprintf(os.Stderr, "[agentbox] dropping unparseable input %s: %v\n", name, jsonErr)
			continue
		}
		_ = os.Remove(path)
		id := in.ID
		if id == "" {
			id = strings.TrimSuffix(name, ".json")
		}
		images := make([]agent.UserImage, 0, len(in.Images))
		for _, img := range in.Images {
			images = append(images, agent.UserImage{
				Path: img.Path, MediaType: img.MediaType, Width: img.Width, Height: img.Height,
			})
		}
		if len(images) == 0 {
			images = nil // a text-only turn carries no image slice at all
		}
		return agent.UserMessage{ID: id, Text: in.Content, Images: images}, true, nil
	}
	return agent.UserMessage{}, false, nil
}

type outputRecord struct {
	Seq  int64  `json:"seq"`
	Type string `json:"type"` // "chunk" | "final" | "turn_end"
	Text string `json:"text"`
}

// ForwardChunk writes an incremental assistant-text delta.
func (f *FSIO) ForwardChunk(c agent.AssistantChunk) error {
	return f.writeOutput(outputRecord{Type: "chunk", Text: c.Text})
}

// ForwardFinal writes the completed assistant message for a turn.
func (f *FSIO) ForwardFinal(m agent.AssistantMessage) error {
	return f.writeOutput(outputRecord{Type: "final", Text: m.Text})
}

// ForwardTurnEnd writes the turn-boundary record: the agent finished its
// turn and is blocked waiting for the next user message.
func (f *FSIO) ForwardTurnEnd() error {
	return f.writeOutput(outputRecord{Type: "turn_end"})
}

func (f *FSIO) writeOutput(rec outputRecord) error {
	rec.Seq = f.seq.Add(1)
	// Zero-padded so a lexical sort of the directory is chronological.
	name := fmt.Sprintf("%010d.json", rec.Seq)
	return writeJSONAtomic(filepath.Join(f.outputDir, name), rec)
}

type specRecord struct {
	Title       string   `json:"title"`
	Goal        string   `json:"goal"`
	Context     string   `json:"context"`
	Acceptance  []string `json:"acceptance_criteria"`
	Assumptions []string `json:"assumptions"`
	OutOfScope  []string `json:"out_of_scope"`
	Readiness   string   `json:"readiness"`
	Notes       string   `json:"readiness_notes"`
	Complexity  string   `json:"complexity"`
	Raw         string   `json:"raw"`
}

// ForwardSpecUpdate overwrites the latest-spec file, after removing the
// plan file: the spec replaces any plan. The runner picks it up the same way
// it polls progress.json today.
func (f *FSIO) ForwardSpecUpdate(s agent.SpecSnapshot) error {
	if err := removeIfExists(f.planPath); err != nil {
		return err
	}
	return writeJSONAtomic(f.specPath, specRecord{
		Title:       s.Title,
		Goal:        s.Goal,
		Context:     s.Context,
		Acceptance:  s.Acceptance,
		Assumptions: s.Assumptions,
		OutOfScope:  s.OutOfScope,
		Readiness:   s.Readiness,
		Notes:       s.Notes,
		Complexity:  s.Complexity,
		Raw:         s.Raw,
	})
}

// ForwardSpecProblem logs that the agent's newest task-spec block couldn't be
// read. It writes no output record: the spec-repair wrapper in RunInteractive
// decides what, if anything, the user sees.
func (f *FSIO) ForwardSpecProblem(problem string) error {
	fmt.Fprintf(os.Stderr, "[agentbox] task-spec block unreadable: %s\n", problem)
	return nil
}

type planRecord struct {
	Tasks []planTaskRecord `json:"tasks"`
	Edges []planEdgeRecord `json:"edges"`
}

type planTaskRecord struct {
	Key          string   `json:"key"`
	Title        string   `json:"title"`
	Goal         string   `json:"goal"`
	Context      string   `json:"context"`
	Acceptance   []string `json:"acceptance_criteria"`
	Assumptions  []string `json:"assumptions"`
	OutOfScope   []string `json:"out_of_scope"`
	Complexity   string   `json:"complexity"`
	Readiness    string   `json:"readiness"`
	Notes        string   `json:"readiness_notes"`
	Repositories []string `json:"repositories"`
}

type planEdgeRecord struct {
	From   string `json:"from"`
	To     string `json:"to"`
	When   string `json:"when"`
	Reason string `json:"reason"`
}

// ForwardPlanUpdate overwrites the latest-plan file, after removing the spec
// file: the plan replaces any spec. If the spec file can't be removed,
// nothing is written.
func (f *FSIO) ForwardPlanUpdate(p agent.PlanSnapshot) error {
	if err := removeIfExists(f.specPath); err != nil {
		return err
	}
	rec := planRecord{
		Tasks: make([]planTaskRecord, 0, len(p.Tasks)),
		Edges: make([]planEdgeRecord, 0, len(p.Edges)),
	}
	for _, t := range p.Tasks {
		rec.Tasks = append(rec.Tasks, planTaskRecord{
			Key:          t.Key,
			Title:        t.Title,
			Goal:         t.Goal,
			Context:      t.Context,
			Acceptance:   t.Acceptance,
			Assumptions:  t.Assumptions,
			OutOfScope:   t.OutOfScope,
			Complexity:   t.Complexity,
			Readiness:    t.Readiness,
			Notes:        t.Notes,
			Repositories: t.Repositories,
		})
	}
	for _, e := range p.Edges {
		rec.Edges = append(rec.Edges, planEdgeRecord{From: e.From, To: e.To, When: e.When, Reason: e.Reason})
	}
	return writeJSONAtomic(f.planPath, rec)
}

// ForwardPlanProblem logs that the agent's newest task-plan block couldn't be
// read. Like ForwardSpecProblem, it writes no output record.
func (f *FSIO) ForwardPlanProblem(problem string) error {
	fmt.Fprintf(os.Stderr, "[agentbox] task-plan block unreadable: %s\n", problem)
	return nil
}

// removeIfExists removes path; a missing file is not an error.
func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", filepath.Base(path), err)
	}
	return nil
}

type repoSuggestionRecord struct {
	Repositories []suggestedRepoRecord `json:"repositories"`
}

type suggestedRepoRecord struct {
	Name       string `json:"name"`
	Reason     string `json:"reason,omitempty"`
	Confidence string `json:"confidence,omitempty"`
}

// ForwardRepoSuggestion overwrites the latest-suggestion file, the same way
// ForwardSpecUpdate overwrites the spec: latest wins and the file is never
// cleared, so a turn that suggests nothing leaves the last suggestion standing
// for the consumer to age out on its own terms.
func (f *FSIO) ForwardRepoSuggestion(s agent.RepoSuggestion) error {
	repos := make([]suggestedRepoRecord, 0, len(s.Repositories))
	for _, r := range s.Repositories {
		repos = append(repos, suggestedRepoRecord{Name: r.Name, Reason: r.Reason, Confidence: r.Confidence})
	}
	return writeJSONAtomic(f.suggestionPath, repoSuggestionRecord{Repositories: repos})
}

type heartbeatRecord struct {
	Ts           int64 `json:"ts"`
	Turns        int   `json:"turns"`
	InputTokens  int   `json:"input_tokens"`
	OutputTokens int   `json:"output_tokens"`
}

// Heartbeat overwrites the liveness file with the latest snapshot.
func (f *FSIO) Heartbeat(s agent.SessionState) error {
	return writeJSONAtomic(f.hbPath, heartbeatRecord{
		Ts:           time.Now().Unix(),
		Turns:        s.Turns,
		InputTokens:  s.InputTokens,
		OutputTokens: s.OutputTokens,
	})
}

// writeJSONAtomic marshals v and writes it via a uniquely-named temp file in
// the same directory, then renames it over path so a reader never sees a
// partially-written file. The temp name is unique (os.CreateTemp), not a
// shared path+".tmp": concurrent writers — to different logical paths, or
// (defensively) the same one — never clobber each other's temp or race on the
// rename. Same-directory keeps the rename atomic (one filesystem).
func writeJSONAtomic(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	// CreateTemp makes the file 0o600; match the previous 0o644 so the runner
	// (reading these back) sees the same perms.
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
