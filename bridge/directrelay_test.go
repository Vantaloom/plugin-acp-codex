package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

func TestDirectCodexRelayParallelToolCoalescingInputImageReasoningAndModel404(t *testing.T) {
	// 1. Model-level 404 on `/v1/responses` is the upstream's answer, forwarded as it is (never a switch to chat)
	var hitChatOnModel404 atomic.Bool
	model404Upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/responses") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"model_not_found","message":"The model 'typo-gpt' does not exist"}}`))
			return
		}
		hitChatOnModel404.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer model404Upstream.Close()

	relay404, err := startDirectCodexRelay(model404Upstream.URL+"/v1", "sk-test", "")
	if err != nil {
		t.Fatalf("startDirectCodexRelay: %v", err)
	}
	defer relay404.Close()

	resp404, err := http.Post(relay404.V1BaseURL()+"/responses", "application/json", strings.NewReader(`{"model":"typo-gpt","input":"hi"}`))
	if err != nil {
		t.Fatalf("POST /responses: %v", err)
	}
	_ = resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound || relay404.chatOnly || hitChatOnModel404.Load() {
		t.Fatalf("expected model_not_found 404 forwarded directly: status=%d chatOnly=%v hitChat=%v",
			resp404.StatusCode, relay404.chatOnly, hitChatOnModel404.Load())
	}

	// 2. Chat-only upstream, named as such (`…/chat/completions`): contiguous `function_call` coalescing, `input_image`
	// translation, and `ReasoningContent` SSE delta
	var capturedChatBody []byte
	chatOnlyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/responses") {
			http.Error(w, "404 page not found", http.StatusNotFound)
			return
		}
		capturedChatBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"Analyzing both files...\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Both files match.\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer chatOnlyUpstream.Close()

	relayChat, err := startDirectCodexRelay(chatOnlyUpstream.URL+"/v1/chat/completions", "sk-test", "")
	if err != nil {
		t.Fatalf("startDirectCodexRelay chat: %v", err)
	}
	defer relayChat.Close()

	codexReq, _ := json.Marshal(map[string]any{
		"model":        "gpt-4.1",
		"instructions": "Be concise",
		"input": []map[string]any{
			{
				"type": "message",
				"role": "user",
				"content": []map[string]any{
					{"type": "input_text", "text": "Compare these:"},
					{"type": "input_image", "image_url": "data:image/png;base64,iVBORw0KGgo="},
				},
			},
			{"type": "function_call", "call_id": "call_a", "name": "read_file", "arguments": `{"path":"a.go"}`},
			{"type": "function_call", "call_id": "call_b", "name": "read_file", "arguments": `{"path":"b.go"}`},
			{"type": "function_call_output", "call_id": "call_a", "output": "package a"},
			{"type": "function_call_output", "call_id": "call_b", "output": "package b"},
		},
	})
	respChat, err := http.Post(relayChat.V1BaseURL()+"/responses", "application/json", bytes.NewReader(codexReq))
	if err != nil {
		t.Fatalf("POST /responses chat fallback: %v", err)
	}
	defer respChat.Body.Close()
	sseOut, _ := io.ReadAll(respChat.Body)
	sseStr := string(sseOut)

	var parsedChat struct {
		Messages []struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			ToolCalls []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(capturedChatBody, &parsedChat); err != nil {
		t.Fatalf("unmarshal captured chat body: %v", err)
	}

	assistantMsgs := 0
	coalescedToolCalls := 0
	sawImageURL := false
	for _, m := range parsedChat.Messages {
		if m.Role == "user" && bytes.Contains(m.Content, []byte(`"image_url"`)) {
			sawImageURL = true
		}
		if m.Role == "assistant" {
			assistantMsgs++
			coalescedToolCalls = len(m.ToolCalls)
		}
	}
	if assistantMsgs != 1 || coalescedToolCalls != 2 {
		t.Fatalf("expected 1 coalesced assistant message with 2 tool_calls, got assistantMsgs=%d toolCalls=%d body=%s",
			assistantMsgs, coalescedToolCalls, string(capturedChatBody))
	}
	if !sawImageURL {
		t.Fatalf("expected input_image translated to image_url part, got %s", string(capturedChatBody))
	}
	if !strings.Contains(sseStr, "response.reasoning_summary_text.delta") || !strings.Contains(sseStr, "Analyzing both files...") {
		t.Fatalf("expected ReasoningContent emitted as response.reasoning_summary_text.delta, got:\n%s", sseStr)
	}
}

func TestCodexBridgeSawMsgDeltaResetResumeUnsubscribeAndConfigValidation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Wire an in-memory mock `codex app-server` peer straight into `Bridge` so this test runs deterministically even on machines without `codex` installed!
	acpInR, acpInW := io.Pipe()
	acpOutR, acpOutW := io.Pipe()
	codexS2BR, codexS2BW := io.Pipe()
	codexB2SR, codexB2SW := io.Pipe()
	defer acpInW.Close()
	defer acpOutW.Close()
	defer codexS2BW.Close()
	defer codexB2SW.Close()

	b := New(acpInR, acpOutW, Options{})
	// Pre-initialize `codexOnce` with our in-memory mock `codexPeer`
	b.codexOnce.Do(func() {
		b.codexPeer = acp.NewPeer(codexS2BR, codexB2SW)
		b.registerCodexServerCallbacks()
	})
	go func() { _ = b.codexPeer.Serve(ctx) }()
	go func() { _ = b.ServeACP(ctx) }()

	mockAppServer := acp.NewPeer(codexB2SR, codexS2BW)
	var unsubscribedThread atomic.Value
	var lastEffort atomic.Value

	mockAppServer.Handle("model/list", func(_ context.Context, _ json.RawMessage) (any, error) {
		return map[string]any{"data": []map[string]any{{"id": "gpt-5.2-codex", "isDefault": true}}}, nil
	})
	mockAppServer.Handle("thread/resume", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ThreadID string `json:"threadId"`
		}
		_ = json.Unmarshal(raw, &p)
		return map[string]any{"thread": map[string]any{"id": p.ThreadID}}, nil
	})
	mockAppServer.Handle("thread/unsubscribe", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ThreadID string `json:"threadId"`
		}
		_ = json.Unmarshal(raw, &p)
		unsubscribedThread.Store(p.ThreadID)
		return map[string]any{}, nil
	})
	mockAppServer.Handle("turn/start", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ThreadID string `json:"threadId"`
			Effort   string `json:"effort"`
		}
		_ = json.Unmarshal(raw, &p)
		lastEffort.Store(p.Effort)
		go func(tid string) {
			time.Sleep(15 * time.Millisecond)
			// Step 1: streamed delta + item/completed
			_ = mockAppServer.Notify("item/started", map[string]any{"threadId": tid, "item": map[string]any{"id": "m1", "type": "agentMessage"}})
			_ = mockAppServer.Notify("item/agentMessage/delta", map[string]any{"threadId": tid, "delta": "Step1-Delta. "})
			_ = mockAppServer.Notify("item/completed", map[string]any{"threadId": tid, "item": map[string]any{"id": "m1", "type": "agentMessage", "text": "Step1-Delta. "}})
			// Tool execution in between
			_ = mockAppServer.Notify("item/started", map[string]any{"threadId": tid, "item": map[string]any{"id": "c1", "type": "commandExecution", "command": "ls"}})
			_ = mockAppServer.Notify("item/completed", map[string]any{"threadId": tid, "item": map[string]any{"id": "c1", "type": "commandExecution", "status": "completed", "aggregatedOutput": "main.go"}})
			// Step 2: NON-DELTA final `agentMessage` delivered only via `item/completed`!
			_ = mockAppServer.Notify("item/completed", map[string]any{"threadId": tid, "item": map[string]any{"id": "m2", "type": "agentMessage", "text": "Step2-Final-NonDelta!"}})
			_ = mockAppServer.Notify("turn/completed", map[string]any{"threadId": tid, "turn": map[string]any{"id": "t-1", "status": "completed"}})
		}(p.ThreadID)
		return map[string]any{"turn": map[string]any{"id": "t-1", "status": "inProgress"}}, nil
	})
	go func() { _ = mockAppServer.Serve(ctx) }()

	hostPeer := acp.NewPeer(acpOutR, acpInW)
	var msgMu sync.Mutex
	var msgBuf strings.Builder
	hostPeer.OnNotify(acp.MethodSessionUpdate, func(_ context.Context, raw json.RawMessage) {
		if u, err := acp.ParseSessionUpdate(raw); err == nil && u.UpdateKind == "agent_message_chunk" && u.Content != nil {
			msgMu.Lock()
			msgBuf.WriteString(u.Content.Text)
			msgMu.Unlock()
		}
	})
	go func() { _ = hostPeer.Serve(ctx) }()

	// 1. Test `session/resume`
	var resResume acp.SessionNewResult
	if err := hostPeer.Call(ctx, acp.MethodSessionResume, acp.SessionResumeParams{
		SessionID: "thread-resumed-42",
		Cwd:       t.TempDir(),
	}, &resResume); err != nil {
		t.Fatalf("session/resume failed: %v", err)
	}
	if resResume.SessionID != "thread-resumed-42" {
		t.Fatalf("unexpected resumed sessionId %q", resResume.SessionID)
	}

	// 2. Test `session/set_config_option` with `reasoning_effort` + invalid effort rejection
	if err := hostPeer.Call(ctx, acp.MethodSessionSetConfig, acp.SessionSetConfigOptionParams{
		SessionID: "thread-resumed-42",
		ConfigID:  "reasoning_effort",
		Value:     "xhigh",
	}, nil); err != nil {
		t.Fatalf("set reasoning_effort=xhigh failed: %v", err)
	}
	if err := hostPeer.Call(ctx, acp.MethodSessionSetConfig, acp.SessionSetConfigOptionParams{
		SessionID: "thread-resumed-42",
		ConfigID:  "reasoning_effort",
		Value:     "bogus-effort",
	}, nil); err == nil {
		t.Fatal("expected bogus reasoning_effort value to fail validation")
	}

	// 3. Run prompt and verify Step 2 non-delta final reply is NOT suppressed by Step 1's `sawMsgDelta`!
	var promptRes acp.SessionPromptResult
	if err := hostPeer.Call(ctx, acp.MethodSessionPrompt, acp.SessionPromptParams{
		SessionID: "thread-resumed-42",
		Prompt:    []acp.ContentBlock{acp.TextBlock("Run ls and summarize")},
	}, &promptRes); err != nil {
		t.Fatalf("session/prompt: %v", err)
	}
	msgMu.Lock()
	gotText := msgBuf.String()
	msgMu.Unlock()
	if gotText != "Step1-Delta. Step2-Final-NonDelta!" {
		t.Fatalf("expected both Step 1 delta and Step 2 non-delta final message without duplication or suppression, got %q", gotText)
	}
	if eff, _ := lastEffort.Load().(string); eff != "xhigh" {
		t.Fatalf("expected reasoning_effort=xhigh forwarded to turn/start, got %q", eff)
	}

	// 4. Test `session/close` calls `thread/unsubscribe`
	if err := hostPeer.Call(ctx, acp.MethodSessionClose, acp.SessionCloseParams{
		SessionID: "thread-resumed-42",
	}, nil); err != nil {
		t.Fatalf("session/close: %v", err)
	}
	if unsub, _ := unsubscribedThread.Load().(string); unsub != "thread-resumed-42" {
		t.Fatalf("expected session/close to invoke thread/unsubscribe for thread-resumed-42, got %q", unsub)
	}
}
