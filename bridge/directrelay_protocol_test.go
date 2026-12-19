package bridge

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// L76 §6-12: the direct endpoint's protocol is fixed by its address. A bare base taken as a Responses endpoint that
// answers "no such API" is reported with how to name a chat endpoint — the relay never probes /responses and quietly
// switches to /chat/completions.
func TestDirectRelayNeverSwitchesProtocolSilently(t *testing.T) {
	var chatHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/responses") {
			http.Error(w, "404 page not found", http.StatusNotFound)
			return
		}
		chatHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	relay, err := startDirectCodexRelay(up.URL+"/v1", "sk", "")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	var terminal string
	relay.onTerminalErr = func(_ int, msg string) { terminal = msg }
	resp, err := http.Post(relay.V1BaseURL()+"/responses", "application/json", strings.NewReader(`{"model":"m","input":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFailedDependency || !strings.Contains(string(raw), "/chat/completions") || chatHits.Load() != 0 {
		t.Fatalf("status %d chatHits %d body %s", resp.StatusCode, chatHits.Load(), raw)
	}
	if !strings.Contains(terminal, "Responses") {
		t.Fatalf("the agent must be told: %q", terminal)
	}
}

// On a chat endpoint the relay wraps Codex's freeform and namespaced tools the gateway's way and turns the calls back;
// an in-body error reaches Codex classified, with the upstream's words; usage carries cached_tokens.
func TestDirectRelayChatToolsAndErrors(t *testing.T) {
	var captured []byte
	answer := ""
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(answer))
	}))
	defer up.Close()
	relay, err := startDirectCodexRelay(up.URL+"/v1/chat/completions", "sk", "")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	req := `{"model":"m","input":[
	  {"type":"message","role":"developer","content":"base prompt"},
	  {"type":"message","role":"user","content":[{"type":"input_text","text":"patch"}]},
	  {"type":"custom_tool_call","call_id":"c0","name":"apply_patch","input":"*** Begin Patch"},
	  {"type":"custom_tool_call_output","call_id":"c0","output":"ok"}],
	 "tools":[
	  {"type":"custom","name":"apply_patch","description":"Edit.","format":{"type":"grammar","syntax":"lark","definition":"start: x"}},
	  {"type":"namespace","name":"multi_agent_v1","tools":[{"type":"function","name":"spawn_agent","parameters":{"type":"object"}}]}]}`

	answer = "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"apply_patch\",\"arguments\":\"{\\\"input\\\":\\\"*** Begin Patch\\\\n*** End Patch\\\"}\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"c2\",\"function\":{\"name\":\"multi_agent_v1__spawn_agent\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":60}}}\n\ndata: [DONE]\n\n"
	resp, err := http.Post(relay.V1BaseURL()+"/responses", "application/json", strings.NewReader(req))
	if err != nil {
		t.Fatal(err)
	}
	sse, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	var chat struct {
		Messages []map[string]any `json:"messages"`
		Tools    []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(captured, &chat)
	var names []string
	for _, tl := range chat.Tools {
		names = append(names, tl.Function.Name)
	}
	if strings.Join(names, ",") != "apply_patch,multi_agent_v1__spawn_agent" {
		t.Fatalf("chat tools = %v", names)
	}
	if chat.Messages[0]["role"] != "system" || chat.Messages[0]["content"] != "base prompt" {
		t.Fatalf("leading developer message must be the system message: %v", chat.Messages[0])
	}
	if !bytes.Contains(captured, []byte(`{\"input\":\"*** Begin Patch\"}`)) {
		t.Fatalf("history custom call not wrapped: %s", captured)
	}
	out := string(sse)
	for _, want := range []string{`"type":"custom_tool_call"`, `"input":"*** Begin Patch\n*** End Patch"`, `"name":"spawn_agent"`, `"namespace":"multi_agent_v1"`, `"cached_tokens":60`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s in:\n%s", want, out)
		}
	}

	answer = "data: {\"error\":{\"type\":\"invalid_request_error\",\"code\":\"context_length_exceeded\",\"message\":\"maximum context length is 8192\"}}\n\n"
	resp, err = http.Post(relay.V1BaseURL()+"/responses", "application/json", strings.NewReader(`{"model":"m","input":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	sse, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(sse), `"code":"context_length_exceeded"`) || !strings.Contains(string(sse), "上游返回 HTTP 200") {
		t.Fatalf("in-body error:\n%s", sse)
	}
}
