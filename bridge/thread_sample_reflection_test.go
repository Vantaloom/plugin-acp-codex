package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

type sampleHarness struct {
	b         *Bridge
	host      *acp.Peer
	appServer *acp.Peer
	mu        sync.Mutex
	samples   []map[string]any
	starts    []map[string]any
	sample    func(map[string]any) (any, error)
}

func newSampleHarness(t *testing.T, opts Options) *sampleHarness {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	acpInR, acpInW := io.Pipe()
	acpOutR, acpOutW := io.Pipe()
	codexS2BR, codexS2BW := io.Pipe()
	codexB2SR, codexB2SW := io.Pipe()
	t.Cleanup(func() { _ = acpInW.Close(); _ = acpOutW.Close(); _ = codexS2BW.Close(); _ = codexB2SW.Close() })
	h := &sampleHarness{b: New(acpInR, acpOutW, opts)}
	h.b.codexOnce.Do(func() {
		h.b.codexPeer = acp.NewPeer(codexS2BR, codexB2SW)
		h.b.registerCodexServerCallbacks()
	})
	go func() { _ = h.b.codexPeer.Serve(ctx) }()
	go func() { _ = h.b.ServeACP(ctx) }()
	h.appServer = acp.NewPeer(codexB2SR, codexS2BW)
	h.appServer.Handle("thread/sample", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		h.mu.Lock()
		h.samples = append(h.samples, p)
		h.mu.Unlock()
		return h.sample(p)
	})
	h.appServer.Handle("thread/start", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		h.mu.Lock()
		h.starts = append(h.starts, p)
		h.mu.Unlock()
		return map[string]any{"thread": map[string]any{"id": "th-new"}, "model": "gpt-x"}, nil
	})
	go func() { _ = h.appServer.Serve(ctx) }()
	h.host = acp.NewPeer(acpOutR, acpInW)
	go func() { _ = h.host.Serve(ctx) }()
	return h
}

func (h *sampleHarness) ask(ctx context.Context, p acp.DangerReflectionParams) (acp.DangerReflectionResult, error) {
	var res acp.DangerReflectionResult
	err := h.host.Call(ctx, acp.MethodVantaloomDangerReflection, p, &res)
	return res, err
}

// Codex reflects through its own thread/sample: while the command waits for the host's answer, the host's question
// goes to the app-server as the sample prompt on the live turn (allowInProgressTurn), and the sample's text and usage
// come back. Nothing is forked by the bridge, so nothing is left to delete.
func TestCodexReflectionSamplesTheLiveTurn(t *testing.T) {
	h := newSampleHarness(t, Options{GatewayBaseURL: "http://gw"})
	text := `<DangerDecision>{"action":"confirm","reflection":"用户要求发布"}</DangerDecision>`
	h.sample = func(map[string]any) (any, error) {
		return map[string]any{"sourceTurnId": "t-1", "responseId": "resp_1", "text": text, "inputTokens": 52000, "cachedInputTokens": 50000, "outputTokens": 40}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h.b.mu.Lock()
	h.b.sessions["th-1"] = &bridgedSession{threadID: "th-1", modeID: "auto", persistent: true, activeTurn: &turnWaiter{turnID: "t-1"}}
	h.b.mu.Unlock()

	reflected := make(chan acp.DangerReflectionResult, 1)
	h.host.Handle(acp.MethodSessionRequestPermission, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.RequestPermissionParams
		_ = json.Unmarshal(raw, &p)
		res, err := h.ask(ctx, acp.DangerReflectionParams{SessionID: "th-1", ToolCallID: p.ToolCall.ToolCallID, Question: "危险反思暂停：…裁决工具", TimeoutMs: 5000})
		if err != nil {
			return nil, err
		}
		reflected <- res
		var allow acp.RequestPermissionResult
		allow.Outcome.Outcome, allow.Outcome.OptionID = "selected", "allow_once"
		return allow, nil
	})
	var answer struct {
		Decision string `json:"decision"`
	}
	if err := h.appServer.Call(ctx, "item/commandExecution/requestApproval", map[string]any{
		"threadId": "th-1", "turnId": "t-1", "itemId": "item_7", "command": "npm publish", "cwd": "D:/w",
	}, &answer); err != nil {
		t.Fatal(err)
	}
	res := <-reflected
	if answer.Decision != "accept" || res.Text != text || res.Error != "" || res.Unsupported != "" {
		t.Fatalf("decision %q result %+v", answer.Decision, res)
	}
	if res.Usage == nil || res.Usage.CachedReadTokens != 50000 || res.Usage.InputTokens != 2000 || res.Usage.OutputTokens != 40 {
		t.Fatalf("usage: %+v", res.Usage)
	}
	s := h.samples[0]
	if s["threadId"] != "th-1" || s["expectedTurnId"] != "t-1" || s["allowInProgressTurn"] != true || s["prompt"] != "危险反思暂停：…裁决工具" {
		t.Fatalf("sample params: %+v", s)
	}
}

func TestCodexReflectionPreconditionsAndFailures(t *testing.T) {
	h := newSampleHarness(t, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess := &bridgedSession{threadID: "th-1", persistent: true, activeTurn: &turnWaiter{turnID: "t-1"}}
	h.b.waiting("th-1", "item_1")
	h.b.mu.Lock()
	h.b.sessions["th-1"] = sess
	h.b.mu.Unlock()

	if res, _ := h.ask(ctx, acp.DangerReflectionParams{SessionID: "th-1", ToolCallID: "item_9", Question: "q"}); res.Unsupported == "" {
		t.Fatalf("not waiting: %+v", res)
	}
	h.sample = func(map[string]any) (any, error) {
		return nil, errors.New("sample source must be a persistent root thread")
	}
	if res, _ := h.ask(ctx, acp.DangerReflectionParams{SessionID: "th-1", ToolCallID: "item_1", Question: "q"}); !strings.Contains(res.Error, "persistent root thread") {
		t.Fatalf("sample error: %+v", res)
	}
	h.sample = func(map[string]any) (any, error) {
		return map[string]any{"sourceTurnId": "t-1", "responseId": "r", "text": nil, "inputTokens": 10, "outputTokens": 3}, nil
	}
	if res, _ := h.ask(ctx, acp.DangerReflectionParams{SessionID: "th-1", ToolCallID: "item_1", Question: "q"}); res.Text != "" || res.Error != "" {
		t.Fatalf("a tool-call attempt is an empty reply (the parser asks again): %+v", res)
	}
	block := make(chan struct{})
	defer close(block)
	h.sample = func(map[string]any) (any, error) { <-block; return map[string]any{}, nil }
	if res, _ := h.ask(ctx, acp.DangerReflectionParams{SessionID: "th-1", ToolCallID: "item_1", Question: "q", TimeoutMs: 300}); !strings.Contains(res.Error, "反思超时") {
		t.Fatalf("timeout: %+v", res)
	}
	sess.mu.Lock()
	sess.persistent = false
	sess.mu.Unlock()
	if res, _ := h.ask(ctx, acp.DangerReflectionParams{SessionID: "th-1", ToolCallID: "item_1", Question: "q"}); res.Unsupported == "" {
		t.Fatalf("an ephemeral (official) thread: %+v", res)
	}
}

// Gateway / direct threads start persistent (thread/sample needs that), official ones stay ephemeral; only the former
// advertise the reflection.
func TestCodexThreadPersistenceAndCapsByTrack(t *testing.T) {
	for _, official := range []bool{false, true} {
		h := newSampleHarness(t, Options{OfficialTrack: official, GatewayBaseURL: "http://gw"})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		var init acp.InitializeResult
		if err := h.host.Call(ctx, acp.MethodInitialize, acp.InitializeParams{ProtocolVersion: acp.V1ProtocolVersion()}, &init); err != nil {
			t.Fatal(err)
		}
		if acp.AgentSupportsDangerReflection(init.AgentCapabilities) == official || acp.AgentWantsVerdictToolQuestion(init.AgentCapabilities) == official {
			t.Fatalf("official=%v caps %+v", official, init.AgentCapabilities)
		}
		var res acp.SessionNewResult
		if err := h.host.Call(ctx, acp.MethodSessionNew, acp.SessionNewParams{Cwd: t.TempDir(), McpServers: []acp.McpServerSpec{}}, &res); err != nil {
			t.Fatal(err)
		}
		cancel()
		h.mu.Lock()
		eph := h.starts[0]["ephemeral"]
		h.mu.Unlock()
		if eph != official {
			t.Fatalf("official=%v thread/start ephemeral=%v", official, eph)
		}
		if s := h.b.lookupSession("th-new"); s == nil || s.persistent == official {
			t.Fatalf("official=%v session %+v", official, s)
		}
	}
}

// A sub-agent's command waits for approval: the question goes to a fork of its own thread that can do nothing, one
// response is the answer, and the fork is let go. Its updates stay out of the conversation.
func TestCodexReflectionOnASubagentsCall(t *testing.T) {
	h := newSampleHarness(t, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h.b.mu.Lock()
	h.b.sessions["root"] = &bridgedSession{threadID: "root", modelID: "main-model", modeID: "auto", persistent: true, activeTurn: &turnWaiter{turnID: "t-1"},
		forkConfig: forkConfig(map[string]any{"model_provider": "vantaloom", "mcp_servers": map[string]any{"vantaloom": map[string]any{}}})}
	h.b.mu.Unlock()
	h.b.addSubagent("root", "spawn", "child", "task", "small-model")

	var fork map[string]any
	var after []string
	h.appServer.Handle("thread/fork", func(_ context.Context, raw json.RawMessage) (any, error) {
		_ = json.Unmarshal(raw, &fork)
		return map[string]any{"thread": map[string]any{"id": "fork-1"}}, nil
	})
	h.appServer.Handle("turn/start", func(context.Context, json.RawMessage) (any, error) {
		go func() {
			item := map[string]any{"type": "agentMessage", "id": "m", "text": "它只是列目录"}
			usage := map[string]any{"last": map[string]any{"inputTokens": 100, "cachedInputTokens": 90, "outputTokens": 5, "totalTokens": 105}}
			_ = h.appServer.Notify("item/agentMessage/delta", map[string]any{"threadId": "fork-1", "delta": "它只是列目录"})
			_ = h.appServer.Notify("item/completed", map[string]any{"threadId": "fork-1", "item": item})
			_ = h.appServer.Notify("thread/tokenUsage/updated", map[string]any{"threadId": "fork-1", "tokenUsage": usage})
		}()
		return map[string]any{"turn": map[string]any{"id": "fork-turn"}}, nil
	})
	for _, m := range []string{"turn/interrupt", "thread/unsubscribe"} {
		h.appServer.Handle(m, func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct{ ThreadID string }
			_ = json.Unmarshal(raw, &p)
			after = append(after, m+" "+p.ThreadID)
			return map[string]any{}, nil
		})
	}
	leaked := make(chan string, 4)
	h.host.OnNotify(acp.MethodSessionUpdate, func(_ context.Context, raw json.RawMessage) { leaked <- string(raw) })
	var res acp.DangerReflectionResult
	h.host.Handle(acp.MethodSessionRequestPermission, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.RequestPermissionParams
		_ = json.Unmarshal(raw, &p)
		var err error
		res, err = h.ask(ctx, acp.DangerReflectionParams{SessionID: p.SessionID, ToolCallID: p.ToolCall.ToolCallID, Question: "q"})
		return acp.RequestPermissionResult{}, err
	})
	if err := h.appServer.Call(ctx, "item/commandExecution/requestApproval", map[string]any{"threadId": "child", "itemId": "item_1", "command": "ls"}, nil); err != nil {
		t.Fatal(err)
	}
	if res.Text != "它只是列目录" || res.Error != "" || res.Unsupported != "" || res.Usage == nil || res.Usage.CachedReadTokens != 90 {
		t.Fatalf("answer: %+v", res)
	}
	cfg, _ := json.Marshal(fork["config"])
	if fork["threadId"] != "child" || fork["ephemeral"] != true || fork["model"] != "small-model" || fork["modelProvider"] != "vantaloom" || fork["sandbox"] != "read-only" ||
		string(cfg) != `{"agents":{"enabled":false},"features":{"shell_tool":false},"model_provider":"vantaloom","web_search":"disabled"}` {
		t.Fatalf("fork: %v", fork)
	}
	if strings.Join(after, ", ") != "turn/interrupt fork-1, thread/unsubscribe fork-1" {
		t.Fatalf("afterwards: %v", after)
	}
	select {
	case u := <-leaked:
		t.Fatalf("the fork shows up in the conversation: %s", u)
	case <-time.After(50 * time.Millisecond):
	}
	if h.b.waitingThread("item_1") != "" || h.b.forkFor("fork-1") != nil {
		t.Fatal("left behind")
	}
}
