package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/deployment-io/agentbox/internal/agent"
	"github.com/deployment-io/agentbox/internal/config"
)

// codexFakeIO delivers one user turn then EOF, and captures forwarded output.
type codexFakeIO struct {
	msgs        chan agent.UserMessage
	chunks      []string
	finals      []string
	specs       []agent.SpecSnapshot
	problems    []string
	suggestions []agent.RepoSuggestion
	plans       []agent.PlanSnapshot
	planProbs   []string
	turnEnds    int
}

func (f *codexFakeIO) ForwardPlanUpdate(p agent.PlanSnapshot) error {
	f.plans = append(f.plans, p)
	return nil
}
func (f *codexFakeIO) ForwardPlanProblem(p string) error {
	f.planProbs = append(f.planProbs, p)
	return nil
}

func (f *codexFakeIO) NextUserMessage(ctx context.Context) (agent.UserMessage, error) {
	select {
	case <-ctx.Done():
		return agent.UserMessage{}, ctx.Err()
	case m, ok := <-f.msgs:
		if !ok {
			return agent.UserMessage{}, io.EOF
		}
		return m, nil
	}
}
func (f *codexFakeIO) Heartbeat(agent.SessionState) error { return nil }
func (f *codexFakeIO) ForwardChunk(c agent.AssistantChunk) error {
	f.chunks = append(f.chunks, c.Text)
	return nil
}
func (f *codexFakeIO) ForwardFinal(m agent.AssistantMessage) error {
	f.finals = append(f.finals, m.Text)
	return nil
}
func (f *codexFakeIO) ForwardSpecUpdate(s agent.SpecSnapshot) error {
	f.specs = append(f.specs, s)
	return nil
}
func (f *codexFakeIO) ForwardSpecProblem(p string) error {
	f.problems = append(f.problems, p)
	return nil
}
func (f *codexFakeIO) ForwardRepoSuggestion(s agent.RepoSuggestion) error {
	f.suggestions = append(f.suggestions, s)
	return nil
}
func (f *codexFakeIO) ForwardTurnEnd() error {
	f.turnEnds++
	return nil
}

// TestRunSession_AppServerHandshakeAndTurn runs the codex driver against a
// simulated App Server, asserting the handshake completes and a turn's
// streamed deltas, final message, and task-spec are forwarded.
func TestRunSession_AppServerHandshakeAndTurn(t *testing.T) {
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()

	fio := &codexFakeIO{msgs: make(chan agent.UserMessage, 1)}
	fio.msgs <- agent.UserMessage{ID: "1", Text: "summarize the repo"}
	close(fio.msgs) // after one turn, NextUserMessage returns io.EOF

	sess := &agent.InteractiveSession{Stdin: stdinW, Stdout: stdoutR, IO: fio, Log: io.Discard}

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		reqs := bufio.NewScanner(stdinR)
		reqs.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		enc := json.NewEncoder(stdoutW)
		readReq := func() bool { return reqs.Scan() }

		readReq() // initialize (id 0)
		_ = enc.Encode(map[string]any{"id": 0, "result": map[string]any{"userAgent": "x"}})
		readReq() // initialized notification (no response)
		readReq() // thread/start (id 1)
		_ = enc.Encode(map[string]any{"id": 1, "result": map[string]any{"thread": map[string]any{"id": "thr_1"}}})
		readReq() // turn/start (id 2)
		_ = enc.Encode(map[string]any{"id": 2, "result": map[string]any{"turn": map[string]any{"id": "t1", "status": "inProgress"}}})
		_ = enc.Encode(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"itemId": "i1", "delta": "Here is "}})
		_ = enc.Encode(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"itemId": "i1", "delta": "the plan."}})
		_ = enc.Encode(map[string]any{"method": "item/completed", "params": map[string]any{"item": map[string]any{
			"type": "agentMessage", "id": "i1",
			"text": "Here is the plan.\n\n```task-spec\n{\"title\":\"T\",\"goal\":\"G\"}\n```",
		}}})
		_ = enc.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"turn": map[string]any{"id": "t1", "status": "completed"}}})

		for reqs.Scan() { // drain until RunSession closes stdin
		}
		_ = stdoutW.Close()
	}()

	errCh := make(chan error, 1)
	go func() {
		errCh <- (&Driver{}).RunSession(context.Background(),
			&config.Config{WorkDir: t.TempDir(), Model: "gpt-5.5", ReadOnly: true}, sess)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("RunSession: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunSession did not finish")
	}
	<-serverDone

	if strings.Join(fio.chunks, "") != "Here is the plan." {
		t.Errorf("streamed chunks = %v, want [Here is  the plan.]", fio.chunks)
	}
	if len(fio.finals) != 1 || strings.Contains(fio.finals[0], "task-spec") {
		t.Errorf("final should be stripped of the spec block: %v", fio.finals)
	}
	if !strings.Contains(fio.finals[0], "Here is the plan.") {
		t.Errorf("final should keep the prose: %v", fio.finals)
	}
	if len(fio.specs) != 1 || fio.specs[0].Goal != "G" {
		t.Errorf("spec = %v, want one with goal G", fio.specs)
	}
}

// TestBuildInteractiveArgs_AppServer checks the launch argv.
func TestBuildInteractiveArgs_AppServer(t *testing.T) {
	args := (&Driver{}).BuildInteractiveArgs(&config.Config{})
	if len(args) == 0 || args[0] != "app-server" {
		t.Errorf("args should start with app-server: %v", args)
	}
}

// TestSandboxMode pins the sandbox to danger-full-access regardless of the
// read-only flag: read-only / workspace-write enforce via bubblewrap, which
// can't create its namespace inside the container, so commands fail before
// running. The container + proxy are the sandbox.
func TestSandboxMode(t *testing.T) {
	for _, ro := range []bool{true, false} {
		if got := sandboxMode(&config.Config{ReadOnly: ro}); got != "danger-full-access" {
			t.Errorf("sandboxMode(ReadOnly=%v) = %q, want danger-full-access", ro, got)
		}
	}
}

// notifLine builds one JSON-RPC notification line. json.Marshal handles all
// escaping (backticks/quotes in the spec block).
func notifLine(method string, params map[string]any) string {
	b, _ := json.Marshal(map[string]any{"method": method, "params": params})
	return string(b)
}

// TestRunTurn_MultipleAgentMessages verifies Codex's progressive narration
// (multiple agentMessage items per turn) is forwarded as one final per item,
// not collapsed into a single turn-final message.
func TestRunTurn_MultipleAgentMessages(t *testing.T) {
	specText := "Here is the plan.\n\n```task-spec\n{\"title\":\"T\",\"goal\":\"G\"}\n```"
	lines := strings.Join([]string{
		notifLine("item/agentMessage/delta", map[string]any{"itemId": "a", "delta": "Looking… "}),
		notifLine("item/completed", map[string]any{"item": map[string]any{"type": "agentMessage", "id": "a", "text": "Looking… done."}}),
		notifLine("item/agentMessage/delta", map[string]any{"itemId": "b", "delta": "Here is the plan."}),
		notifLine("item/completed", map[string]any{"item": map[string]any{"type": "agentMessage", "id": "b", "text": specText}}),
		notifLine("turn/completed", map[string]any{"turn": map[string]any{"id": "t", "status": "completed"}}),
	}, "\n") + "\n"

	sink := &codexFakeIO{}
	r := newRPCReader(strings.NewReader(lines), io.Discard)
	if err := r.runTurn(sink); err != nil {
		t.Fatalf("runTurn: %v", err)
	}

	if len(sink.finals) != 2 {
		t.Fatalf("expected 2 finals (one per agent message), got %d: %v", len(sink.finals), sink.finals)
	}
	if sink.finals[0] != "Looking… done." {
		t.Errorf("finals[0] = %q, want %q", sink.finals[0], "Looking… done.")
	}
	if sink.finals[1] != "Here is the plan." {
		t.Errorf("finals[1] = %q, want %q (spec stripped)", sink.finals[1], "Here is the plan.")
	}
	if len(sink.specs) != 1 || sink.specs[0].Goal != "G" {
		t.Errorf("specs = %v, want one with goal G", sink.specs)
	}
	if len(sink.problems) != 0 {
		t.Errorf("problems = %q, want none for a valid spec", sink.problems)
	}
	if sink.turnEnds != 1 {
		t.Errorf("turnEnds = %d, want 1 (emitted at turn/completed, after the finals)", sink.turnEnds)
	}
}

// TestRunTurn_BrokenSpecReportsProblem: a block that doesn't parse is
// reported via ForwardSpecProblem (no spec update) and still stripped.
func TestRunTurn_BrokenSpecReportsProblem(t *testing.T) {
	specText := "Here is the plan.\n\n```task-spec\n{\"title\":\"T\",\"acceptance_criteria\":[\"<a href=\"#x\">\"]}\n```"
	lines := strings.Join([]string{
		notifLine("item/completed", map[string]any{"item": map[string]any{"type": "agentMessage", "id": "b", "text": specText}}),
		notifLine("turn/completed", map[string]any{"turn": map[string]any{"id": "t", "status": "completed"}}),
	}, "\n") + "\n"

	sink := &codexFakeIO{}
	r := newRPCReader(strings.NewReader(lines), io.Discard)
	if err := r.runTurn(sink); err != nil {
		t.Fatalf("runTurn: %v", err)
	}
	if len(sink.specs) != 0 {
		t.Errorf("specs = %v, want none", sink.specs)
	}
	if len(sink.problems) != 1 || !strings.Contains(sink.problems[0], "line 1, column") {
		t.Errorf("problems = %q, want one with a position", sink.problems)
	}
	if len(sink.finals) != 1 || sink.finals[0] != "Here is the plan." {
		t.Errorf("finals = %q, want the prose with the block stripped", sink.finals)
	}
}

// TestRunTurn_FailedTurnStillEmitsTurnEnd pins the boundary on failure: a
// consumer gating its composer on the turn boundary must not hang when the
// turn fails instead of completing.
func TestRunTurn_FailedTurnStillEmitsTurnEnd(t *testing.T) {
	lines := strings.Join([]string{
		notifLine("item/agentMessage/delta", map[string]any{"itemId": "a", "delta": "Working…"}),
		notifLine("turn/failed", map[string]any{"turn": map[string]any{"id": "t", "status": "failed"}}),
	}, "\n") + "\n"

	sink := &codexFakeIO{}
	r := newRPCReader(strings.NewReader(lines), io.Discard)
	if err := r.runTurn(sink); err != nil {
		t.Fatalf("runTurn: %v", err)
	}
	if sink.turnEnds != 1 {
		t.Errorf("turnEnds = %d, want 1 on turn/failed", sink.turnEnds)
	}
}

// TestRunTurn_RetriedErrorContinuesTurn: an error the server says it will
// retry is logged, and the turn still delivers its answer.
func TestRunTurn_RetriedErrorContinuesTurn(t *testing.T) {
	lines := strings.Join([]string{
		notifLine("error", map[string]any{
			"error": map[string]any{
				"message":           "Reconnecting... 2/5",
				"additionalDetails": "unexpected status 404 Not Found",
			},
			"willRetry": true, "threadId": "thr_1", "turnId": "t",
		}),
		notifLine("item/completed", map[string]any{"item": map[string]any{"type": "agentMessage", "id": "a", "text": "Done."}}),
		notifLine("turn/completed", map[string]any{"turn": map[string]any{"id": "t", "status": "completed"}}),
	}, "\n") + "\n"

	sink := &codexFakeIO{}
	var log strings.Builder
	r := newRPCReader(strings.NewReader(lines), &log)
	if err := r.runTurn(sink); err != nil {
		t.Fatalf("runTurn: %v", err)
	}
	if len(sink.finals) != 1 || sink.finals[0] != "Done." {
		t.Errorf("finals = %q, want the answer sent after the retry", sink.finals)
	}
	if sink.turnEnds != 1 {
		t.Errorf("turnEnds = %d, want 1", sink.turnEnds)
	}
	for _, want := range []string{"Reconnecting... 2/5", "unexpected status 404 Not Found"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log = %q, want it to contain %q", log.String(), want)
		}
	}
}

// TestRunTurn_FatalErrorReportsNestedMessage: any error not marked for retry
// ends the session and names its cause.
func TestRunTurn_FatalErrorReportsNestedMessage(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]any
	}{
		{"willRetry false", map[string]any{"error": map[string]any{"message": "model gone"}, "willRetry": false}},
		{"willRetry absent", map[string]any{"error": map[string]any{"message": "model gone"}}},
		{"flat message", map[string]any{"message": "model gone"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines := notifLine("error", tc.params) + "\n" +
				notifLine("turn/completed", map[string]any{}) + "\n"
			r := newRPCReader(strings.NewReader(lines), io.Discard)
			err := r.runTurn(&codexFakeIO{})
			if err == nil || !strings.Contains(err.Error(), "model gone") {
				t.Errorf("runTurn error = %v, want it to carry %q", err, "model gone")
			}
		})
	}
}

func TestTurnInput(t *testing.T) {
	cases := []struct {
		name   string
		images []agent.UserImage
		want   []inputItem
	}{
		{"no images is the request that always shipped", nil, []inputItem{{Type: "text", Text: "hello"}}},
		{"one localImage item per image, after the text", []agent.UserImage{
			{Path: "/work/uploads/a-shot.png", MediaType: "image/png", Width: 1280, Height: 800},
			{Path: "/work/uploads/b.jpg", MediaType: "image/jpeg"},
		}, []inputItem{
			{Type: "text", Text: "hello"},
			{Type: "localImage", Path: "/work/uploads/a-shot.png"},
			{Type: "localImage", Path: "/work/uploads/b.jpg"},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := turnInput("hello", tc.images)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("turnInput = %+v, want %+v", got, tc.want)
			}
			// The wire shape matters as much as the struct: a text item must
			// not grow a "path" key, and an image item must not carry an
			// empty "text" — codex ignores unknown fields today, but the
			// documented localImage item is {type, path} and nothing else.
			b, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if tc.images == nil && string(b) != `[{"type":"text","text":"hello"}]` {
				t.Errorf("text-only request = %s", b)
			}
			if tc.images != nil && !strings.Contains(string(b), `{"type":"localImage","path":"/work/uploads/a-shot.png"}`) {
				t.Errorf("request = %s", b)
			}
		})
	}
}

// A streamed task-plan block is held back from the chunks, so its JSON never
// shows while it streams; the prose around it streams as usual.
func TestRunTurn_StreamedPlanHidden(t *testing.T) {
	full := "The plan.\n\n" + planBlock + "\nDone."
	var lines []string
	for i := 0; i < len(full); i += 5 {
		lines = append(lines, notifLine("item/agentMessage/delta", map[string]any{"itemId": "a", "delta": full[i:min(i+5, len(full))]}))
	}
	lines = append(lines,
		notifLine("item/completed", map[string]any{"item": map[string]any{"type": "agentMessage", "id": "a", "text": full}}),
		notifLine("turn/completed", map[string]any{"turn": map[string]any{"id": "t", "status": "completed"}}),
	)

	sink := &codexFakeIO{}
	r := newRPCReader(strings.NewReader(strings.Join(lines, "\n")+"\n"), io.Discard)
	if err := r.runTurn(sink); err != nil {
		t.Fatalf("runTurn: %v", err)
	}
	if got := strings.Join(sink.chunks, ""); got != "The plan.\n\nDone." {
		t.Errorf("streamed chunks = %q, want the prose without the plan", got)
	}
	if len(sink.plans) != 1 {
		t.Errorf("plans = %d, want 1", len(sink.plans))
	}
}
