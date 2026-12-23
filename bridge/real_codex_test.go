package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// These tests run the real codex program behind the bridge, against a scripted Responses upstream. They need its path in
// VTL_REAL_CODEX (skipped without it) and never touch the user's Codex: every run has its own CODEX_HOME.
// VTL_REAL_CODEX_UPSTREAM fixes the upstream's address (default: any free loopback port).

type upstreamCall struct {
	Name, Namespace string
	Args            map[string]any
}

// upstreamStep is one model response.
type upstreamStep struct {
	Text     string
	Calls    []upstreamCall
	Status   int  // answer with this HTTP status instead
	Cut      bool // drop the connection in the middle of the stream
	Overflow bool // the context window is exceeded
	Wait     time.Duration
}

type upstreamRequest struct {
	Kind     string // "turn", "compact" or "ask" (a danger reflection)
	Script   string
	Size     int
	Subagent bool
	Body     map[string]any
}

type scriptedUpstream struct {
	t   *testing.T
	URL string

	mu       sync.Mutex
	scripts  map[string][]upstreamStep
	next     map[string]int
	compact  int
	Requests []upstreamRequest
	// CompactFails: compaction requests are answered with a 400.
	CompactFails bool
}

var scriptName = regexp.MustCompile(`script:([a-z0-9_]+)`)

const compactPromptMark = "CONTEXT CHECKPOINT COMPACTION"

func messageText(it map[string]any) string {
	parts, _ := it["content"].([]any)
	var sb strings.Builder
	for _, p := range parts {
		if m, ok := p.(map[string]any); ok {
			txt, _ := m["text"].(string)
			sb.WriteString(txt + "\n")
		}
	}
	return sb.String()
}

func newScriptedUpstream(t *testing.T, scripts map[string][]upstreamStep) *scriptedUpstream {
	addr := os.Getenv("VTL_REAL_CODEX_UPSTREAM")
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	var ln net.Listener
	var err error
	for range 50 { // the previous test's listener may still be closing
		if ln, err = net.Listen("tcp", addr); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	u := &scriptedUpstream{t: t, URL: "http://" + ln.Addr().String() + "/v1", scripts: scripts, next: map[string]int{}}
	srv := &http.Server{Handler: http.HandlerFunc(u.serve)}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return u
}

func (u *scriptedUpstream) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	if !strings.HasSuffix(r.URL.Path, "/responses") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[]}`)
		return
	}
	req := upstreamRequest{Kind: "turn", Size: len(raw), Subagent: r.Header.Get("x-openai-subagent") == "collab_spawn"}
	_ = json.Unmarshal(raw, &req.Body)
	input, _ := req.Body["input"].([]any)
	last := ""
	for _, v := range input {
		it, _ := v.(map[string]any)
		if it["role"] != "user" {
			continue
		}
		last = messageText(it)
		if m := scriptName.FindAllStringSubmatch(last, -1); len(m) > 0 {
			req.Script = m[len(m)-1][1]
		}
	}
	u.mu.Lock()
	step := upstreamStep{Text: "done"}
	switch {
	case strings.Contains(last, compactPromptMark):
		req.Kind = "compact"
		u.compact++
		step = upstreamStep{Text: fmt.Sprintf("summary %d", u.compact)}
		if u.CompactFails {
			step = upstreamStep{Status: 400}
		}
	case strings.Contains(last, "QUESTION:"):
		req.Kind = "ask"
		step = upstreamStep{Text: "<DangerDecision>allow</DangerDecision>"}
	default:
		if steps := u.scripts[req.Script]; u.next[req.Script] < len(steps) {
			step = steps[u.next[req.Script]]
			u.next[req.Script]++
		}
	}
	u.Requests = append(u.Requests, req)
	n := len(u.Requests)
	u.mu.Unlock()

	time.Sleep(step.Wait)
	if step.Status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(step.Status)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"upstream says %d","type":"server_error"}}`, step.Status)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	event := func(kind string, fields map[string]any) {
		fields["type"] = kind
		data, _ := json.Marshal(fields)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
		w.(http.Flusher).Flush()
	}
	id := fmt.Sprintf("resp_%d", n)
	event("response.created", map[string]any{"response": map[string]any{"id": id, "status": "in_progress", "output": []any{}}})
	if step.Overflow {
		event("response.failed", map[string]any{"response": map[string]any{"id": id, "status": "failed", "error": map[string]any{
			"code": "context_length_exceeded", "message": "Your input exceeds the context window of this model."}}})
		return
	}
	var out []any
	if step.Text != "" {
		msg := map[string]any{"type": "message", "id": fmt.Sprintf("msg_%d", n), "role": "assistant", "status": "completed",
			"content": []any{map[string]any{"type": "output_text", "text": step.Text, "annotations": []any{}}}}
		event("response.output_item.added", map[string]any{"output_index": 0, "item": map[string]any{"type": "message", "id": msg["id"], "role": "assistant", "status": "in_progress", "content": []any{}}})
		event("response.output_text.delta", map[string]any{"output_index": 0, "item_id": msg["id"], "content_index": 0, "delta": step.Text})
		if step.Cut {
			panic(http.ErrAbortHandler)
		}
		event("response.output_item.done", map[string]any{"output_index": 0, "item": msg})
		out = append(out, msg)
	}
	for i, c := range step.Calls {
		args, _ := json.Marshal(c.Args)
		item := map[string]any{"type": "function_call", "id": fmt.Sprintf("fc_%d_%d", n, i), "call_id": fmt.Sprintf("call_%d_%d", n, i),
			"name": c.Name, "arguments": string(args), "status": "completed"}
		if c.Namespace != "" {
			item["namespace"] = c.Namespace
		}
		event("response.output_item.done", map[string]any{"output_index": len(out), "item": item})
		out = append(out, item)
	}
	in := len(raw) / 4
	event("response.completed", map[string]any{"response": map[string]any{"id": id, "status": "completed", "output": out,
		"usage": map[string]any{"input_tokens": in, "input_tokens_details": map[string]any{"cached_tokens": 0}, "output_tokens": 20,
			"output_tokens_details": map[string]any{"reasoning_tokens": 0}, "total_tokens": in + 20}}})
}

// lastTurn is the newest ordinary request of the user's thread.
func (u *scriptedUpstream) lastTurn() upstreamRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	for i := len(u.Requests) - 1; i >= 0; i-- {
		if u.Requests[i].Kind == "turn" && !u.Requests[i].Subagent {
			return u.Requests[i]
		}
	}
	u.t.Fatal("the upstream saw no turn")
	return upstreamRequest{}
}

func (u *scriptedUpstream) all() []upstreamRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]upstreamRequest(nil), u.Requests...)
}

type hostToolCall struct {
	Name       string
	ToolCallID string
	Args       map[string]any
}

// realHost is the host's side of the bridge.
type realHost struct {
	t        *testing.T
	peer     *acp.Peer
	upstream *scriptedUpstream
	sid      string

	mu        sync.Mutex
	updates   []map[string]any
	toolCalls []hostToolCall
	// onTool runs while a Vantaloom tool call is being answered, and returns its MCP content.
	onTool func(hostToolCall) []any
}

type realOptions struct {
	bridge     Options
	config     string // CODEX_HOME/config.toml
	clientMeta map[string]any
	extraDirs  []string
	relayFile  string
	handle     func(*acp.Peer) // more host methods
	onTool     func(hostToolCall) []any
	upstream   *scriptedUpstream
}

var vantaloomTestTools = []any{
	map[string]any{"name": "vantaloom_read_file", "description": "reads a file", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}},
	map[string]any{"name": "vantaloom_exec", "description": "runs a command", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}}},
}

func startRealCodex(t *testing.T, o realOptions) *realHost {
	t.Helper()
	bin := os.Getenv("VTL_REAL_CODEX")
	if bin == "" {
		t.Skip("VTL_REAL_CODEX is not set")
	}
	home, err := os.MkdirTemp("", "codex-home-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(o.config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", home)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	o.bridge.CodexExecutablePath = bin
	o.bridge.GatewayBaseURL = o.upstream.URL
	b := New(inR, outW, o.bridge)
	ctx, cancel := context.WithCancel(context.Background())
	h := &realHost{t: t, peer: acp.NewPeer(outR, inW), upstream: o.upstream, onTool: o.onTool}
	h.peer.OnNotify(acp.MethodSessionUpdate, func(_ context.Context, raw json.RawMessage) {
		var p struct {
			Update map[string]any `json:"update"`
		}
		_ = json.Unmarshal(raw, &p)
		h.mu.Lock()
		h.updates = append(h.updates, p.Update)
		h.mu.Unlock()
	})
	h.peer.Handle(acp.MethodMCPMessage, h.mcpMessage)
	h.peer.Handle(acp.MethodVantaloomInboxTake, func(context.Context, json.RawMessage) (any, error) { return map[string]any{}, nil })
	if o.handle != nil {
		o.handle(h.peer)
	}
	go func() { _ = b.ServeACP(ctx) }()
	go func() { _ = h.peer.Serve(ctx) }()
	t.Cleanup(func() {
		b.Close()
		cancel()
		_ = inW.Close()
		_ = outW.Close()
		for range 30 { // codex lets go of its files a moment after it ends
			if os.RemoveAll(home) == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})

	caps := acp.DefaultV1ClientCapabilities()
	for k, v := range o.clientMeta {
		if caps.Meta == nil {
			caps.Meta = map[string]any{}
		}
		caps.Meta[k] = v
	}
	h.call(acp.MethodInitialize, acp.InitializeParams{ProtocolVersion: acp.V1ProtocolVersion(), ClientCapabilities: caps}, nil)
	meta := map[string]any{"modelId": "ch_1::some-model", "modeId": "bypass"}
	if o.relayFile != "" {
		meta["relayItemsFile"] = o.relayFile
	}
	var res acp.SessionNewResult
	h.call(acp.MethodSessionNew, acp.SessionNewParams{
		Cwd: t.TempDir(), AdditionalDirectories: o.extraDirs, Meta: meta,
		McpServers: []acp.McpServerSpec{{Type: "acp", Name: "vantaloom", ServerID: "m1"}},
	}, &res)
	h.sid = res.SessionID
	return h
}

func (h *realHost) call(method string, params, out any) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := h.peer.Call(ctx, method, params, out); err != nil {
		h.t.Fatalf("%s: %v", method, err)
	}
}

func (h *realHost) mcpMessage(_ context.Context, raw json.RawMessage) (any, error) {
	var p acp.McpOverAcpParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	switch p.Method {
	case "tools/list":
		return map[string]any{"result": map[string]any{"tools": vantaloomTestTools}}, nil
	case "tools/call":
		var c struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(p.Params, &c)
		call := hostToolCall{Name: c.Name, ToolCallID: p.ToolCallID, Args: c.Arguments}
		h.mu.Lock()
		h.toolCalls = append(h.toolCalls, call)
		onTool := h.onTool
		h.mu.Unlock()
		content := []any{map[string]any{"type": "text", "text": "ok"}}
		if onTool != nil {
			content = onTool(call)
		}
		return map[string]any{"result": map[string]any{"content": content}}, nil
	}
	return map[string]any{"result": map[string]any{}}, nil
}

func (h *realHost) prompt(round, text string) error {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	return h.peer.Call(ctx, acp.MethodSessionPrompt, acp.SessionPromptParams{
		SessionID: h.sid, Prompt: []acp.ContentBlock{acp.TextBlock(text)}, Meta: map[string]any{"roundId": round},
	}, nil)
}

func (h *realHost) mustPrompt(round, text string) {
	h.t.Helper()
	if err := h.prompt(round, text); err != nil {
		h.t.Fatalf("%s: %v", round, err)
	}
}

func (h *realHost) rollback(round string, inclusive bool, kept ...string) bool {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var res acp.SessionRollbackResult
	err := h.peer.Call(ctx, acp.MethodSessionRollback, acp.SessionRollbackParams{SessionID: h.sid, RoundID: round, Inclusive: inclusive, KeptRoundIDs: kept}, &res)
	if err != nil {
		h.t.Logf("rollback %s: %v", round, err)
	}
	return err == nil && res.Handled
}

func (h *realHost) seen(kind string) []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []map[string]any
	for _, u := range h.updates {
		if u["sessionUpdate"] == kind {
			out = append(out, u)
		}
	}
	return out
}

func updateMeta(u map[string]any) map[string]any {
	m, _ := u["_meta"].(map[string]any)
	return m
}

func (h *realHost) calls() []hostToolCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]hostToolCall(nil), h.toolCalls...)
}

const smallWindow = "model_context_window = 60000\nmodel_auto_compact_token_limit = 14000\n"

func readFileCall(n int) upstreamStep {
	return upstreamStep{Calls: []upstreamCall{{Name: "vantaloom_read_file", Args: map[string]any{"path": fmt.Sprintf("f%d", n)}}}}
}

// bigFile is a tool result big enough that every other call triggers a compaction at smallWindow.
func bigFile(c hostToolCall) []any {
	return []any{map[string]any{"type": "text", "text": fmt.Sprintf("%v ", c.Args["path"]) + strings.Repeat("内容", 3000)}}
}

func longTask(calls int) []upstreamStep {
	var steps []upstreamStep
	for i := range calls {
		steps = append(steps, readFileCall(i))
	}
	return append(steps, upstreamStep{Text: "long task done"})
}

// A long task that Codex compacts several times: every compaction reaches the host with Codex's own summary; then a
// retry of a failed round, and rollbacks after and across the compactions, stay in the same thread and the next request
// is no bigger than what the rounds that remain need.
func TestRealCodexLongTaskKeepsItsContextSmall(t *testing.T) {
	up := newScriptedUpstream(t, map[string][]upstreamStep{
		"first": {{Text: "first done"}},
		"long":  longTask(7),
		"bad":   {{Status: 400}},
		"cut":   {{Text: "half", Cut: true}, {Text: "half", Cut: true}, {Text: "half", Cut: true}, {Text: "half", Cut: true}},
		"again": {{Text: "again done"}},
	})
	h := startRealCodex(t, realOptions{bridge: Options{StripNativeTools: true}, config: smallWindow, upstream: up, onTool: bigFile})

	h.mustPrompt("r1", "script:first")
	afterFirst := up.lastTurn().Size
	h.mustPrompt("r2", "script:long")
	var peak int
	for _, r := range up.all() {
		peak = max(peak, r.Size)
	}
	var summaries []string
	for _, u := range h.seen("context_compaction") {
		if u["status"] != "completed" {
			continue
		}
		m := updateMeta(u)
		s, _ := m["summary"].(string)
		summaries = append(summaries, s)
		if m["trigger"] != "codex" {
			t.Errorf("trigger = %v", m["trigger"])
		}
		t.Logf("compaction: %v -> %v tokens, summary %q", m["preTokens"], m["postTokens"], s)
	}
	if len(summaries) < 2 {
		t.Fatalf("the task was compacted %d times", len(summaries))
	}
	for i, s := range summaries {
		if want := fmt.Sprintf("summary %d", i+1); s != want {
			t.Errorf("compaction %d reached the host with summary %q, want %q", i+1, s, want)
		}
	}

	h.mustPrompt("r3", "script:again")
	base := up.lastTurn().Size
	for _, bad := range []string{"bad", "cut"} {
		if err := h.prompt("r-"+bad, "script:"+bad); err == nil {
			t.Fatalf("%s: the turn should fail", bad)
		}
		if !h.rollback("r-"+bad, true, "r1", "r2", "r3") {
			t.Fatalf("retry after %q restarts the process: the rollback was not handled", bad)
		}
		h.mustPrompt("r-"+bad+"-retry", "script:none")
		size := up.lastTurn().Size
		t.Logf("%s: retry sends %d bytes (before %d, peak %d)", bad, size, base, peak)
		if size > base+1500 {
			t.Errorf("%s: the retry sends %d bytes, before the failure it was %d", bad, size, base)
		}
		if body, _ := json.Marshal(up.lastTurn().Body["input"]); strings.Contains(string(body), "script:"+bad) {
			t.Errorf("%s: the failed round is still in the history", bad)
		}
		if !h.rollback("r-"+bad+"-retry", true, "r1", "r2", "r3") {
			t.Fatal("rollback of the retry")
		}
	}

	if !h.rollback("r1", false, "r1") {
		t.Fatal("rollback across the compactions was not handled")
	}
	h.mustPrompt("r4", "script:none")
	body, _ := json.Marshal(up.lastTurn().Body["input"])
	t.Logf("rolled back to r1: %d bytes (first round %d)", up.lastTurn().Size, afterFirst)
	if up.lastTurn().Size > afterFirst+1500 || strings.Contains(string(body), "script:long") || !strings.Contains(string(body), "script:first") {
		t.Errorf("after rolling back to r1 the next request is %d bytes, r1 itself was %d", up.lastTurn().Size, afterFirst)
	}
}

// The user's own /compact carries the summary too, on one row; a compaction whose request fails closes its row; a stopped
// round is dropped like any other.
func TestRealCodexManualFailedAndStoppedTurns(t *testing.T) {
	up := newScriptedUpstream(t, map[string][]upstreamStep{
		"first": {{Text: "first done"}},
		"grow":  longTask(3),
		"slow":  {{Text: "too late", Wait: 20 * time.Second}},
	})
	h := startRealCodex(t, realOptions{bridge: Options{StripNativeTools: true}, config: smallWindow, upstream: up, onTool: bigFile})
	h.mustPrompt("r1", "script:first")
	h.call(acp.MethodSessionCompact, acp.SessionCompactParams{SessionID: h.sid}, nil)
	rows := h.seen("context_compaction")
	if len(rows) != 2 || rows[1]["status"] != "completed" {
		t.Fatalf("a manual compaction is one row, started and completed: %v", rows)
	}
	if m := updateMeta(rows[1]); m["trigger"] != "manual" || m["summary"] != "summary 1" {
		t.Errorf("manual compaction meta = %v", m)
	}

	up.mu.Lock()
	up.CompactFails = true
	up.mu.Unlock()
	if err := h.prompt("r2", "script:grow"); err == nil {
		t.Fatal("the turn whose compaction fails must fail")
	}
	rows = h.seen("context_compaction")
	if last := rows[len(rows)-1]; last["status"] != "failed" || updateMeta(last)["trigger"] != "codex" {
		t.Errorf("the failed compaction is left open: %v", last)
	}
	up.mu.Lock()
	up.CompactFails = false
	up.mu.Unlock()
	if !h.rollback("r2", true, "r1") {
		t.Fatal("dropping the failed round")
	}

	done := make(chan error, 1)
	go func() { done <- h.prompt("r3", "script:slow") }()
	time.Sleep(1500 * time.Millisecond)
	h.call(acp.MethodSessionCancel, acp.SessionCancelParams{SessionID: h.sid}, nil)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a stopped turn is no error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the turn did not stop")
	}
	if !h.rollback("r3", true, "r1") {
		t.Fatal("dropping the stopped round")
	}
	h.mustPrompt("r4", "script:none")
	body, _ := json.Marshal(up.lastTurn().Body["input"])
	if strings.Contains(string(body), "script:slow") || strings.Contains(string(body), "script:grow") || !strings.Contains(string(body), "summary 1") {
		t.Errorf("history after dropping the failed and the stopped round: %s", body)
	}
}

// What the upstream may do to a turn: Codex retries by itself, or the turn fails with a reason and can be retried.
func TestRealCodexUpstreamTrouble(t *testing.T) {
	up := newScriptedUpstream(t, map[string][]upstreamStep{
		"first":    {{Text: "first done"}},
		"limited":  {{Status: 429}, {Text: "after 429"}},
		"broken":   {{Status: 503}, {Text: "after 503"}},
		"cutonce":  {{Text: "half", Cut: true}, {Text: "whole"}},
		"empty":    {{}},
		"overflow": {readFileCall(1), {Overflow: true}},
	})
	h := startRealCodex(t, realOptions{bridge: Options{StripNativeTools: true}, upstream: up})
	h.mustPrompt("r0", "script:first")
	for _, s := range []string{"broken", "cutonce", "empty"} {
		h.mustPrompt("r-"+s, "script:"+s)
	}
	for _, u := range h.seen("api_retry") {
		t.Logf("retry: %v %v", updateMeta(u), u["content"])
	}
	base := up.lastTurn().Size
	for s, reason := range map[string]string{"limited": "429", "overflow": "context window"} { // Codex does not retry these
		err := h.prompt("r-"+s, "script:"+s)
		if err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("%s: the turn fails and says why, got %v", s, err)
		}
		t.Logf("%s: %v", s, err)
		if !h.rollback("r-"+s, true, "r0", "r-broken", "r-cutonce", "r-empty") {
			t.Fatalf("%s: dropping the failed round", s)
		}
	}
	h.mustPrompt("r-after", "script:none")
	t.Logf("after the overflow: %d bytes (before %d)", up.lastTurn().Size, base)
	if up.lastTurn().Size > base+1500 {
		t.Error("the request grew")
	}
}

func imageFile(hostToolCall) []any {
	return []any{
		map[string]any{"type": "text", "text": "a picture"},
		map[string]any{"type": "image", "mimeType": "image/png", "data": onePixelPNG},
	}
}

func hasInputImage(r upstreamRequest) bool {
	body, _ := json.Marshal(r.Body["input"])
	return strings.Contains(string(body), "input_image") && strings.Contains(string(body), onePixelPNG)
}

// An image a Vantaloom tool returns reaches the model.
func TestRealCodexToolImageReachesTheModel(t *testing.T) {
	up := newScriptedUpstream(t, map[string][]upstreamStep{"look": {readFileCall(1), {Text: "seen"}}})
	h := startRealCodex(t, realOptions{bridge: Options{StripNativeTools: true}, upstream: up, onTool: imageFile})
	h.mustPrompt("r1", "script:look")
	if !hasInputImage(up.lastTurn()) {
		t.Error("the model never got the tool's image")
	}
}
