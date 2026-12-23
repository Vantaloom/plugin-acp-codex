package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// mountedBridge is a bridge whose session "root" (with sub-agent "child") has the tool "look" mounted; the host answers
// calls with answer. rows returns the updates the host got, as "kind status id tool".
func mountedBridge(t *testing.T, answer func(context.Context, acp.McpOverAcpParams) (any, error)) (b *Bridge, post func(session, body string) (*http.Response, string), rows func() []string) {
	t.Helper()
	bridgeIn, clientOut := io.Pipe()
	clientIn, bridgeOut := io.Pipe()
	b = &Bridge{acpPeer: acp.NewPeer(bridgeIn, bridgeOut), sessions: map[string]*bridgedSession{}}
	client := acp.NewPeer(clientIn, clientOut)
	var mu sync.Mutex
	var got []string
	client.OnNotify(acp.MethodSessionUpdate, func(_ context.Context, raw json.RawMessage) {
		var p struct {
			Update struct {
				SessionUpdate, Status, ToolCallID string
				RawOutput                         string
				Meta                              map[string]any `json:"_meta"`
			} `json:"update"`
		}
		_ = json.Unmarshal(raw, &p)
		parent, _ := p.Update.Meta[acp.MetaParentToolCallID].(string)
		mu.Lock()
		got = append(got, strings.TrimSpace(strings.Join([]string{p.Update.SessionUpdate, p.Update.Status, p.Update.ToolCallID, p.Update.RawOutput, parent}, " ")))
		mu.Unlock()
	})
	client.Handle(acp.MethodMCPMessage, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.McpOverAcpParams
		_ = json.Unmarshal(raw, &p)
		return answer(ctx, p)
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = b.acpPeer.Serve(ctx) }()
	go func() { _ = client.Serve(ctx) }()
	tools := map[string]bridgedMCPTool{"look": {Spec: acp.ToolSpec{Name: "look"}, CodexKey: "look", ACPKind: "read", Server: acp.McpServerSpec{Type: "acp", ServerID: "m1"}}}
	entry, err := b.mountTools(tools, []map[string]any{{"type": "function", "name": "look", "description": "looks", "inputSchema": map[string]any{"type": "object"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); b.closeMount() })
	b.sessions["root"] = &bridgedSession{threadID: "root", tools: tools, toolsMounted: true}
	b.addSubagent("root", "spawn1", "child", "a task", "")
	post = func(session, body string) (*http.Response, string) {
		req, _ := http.NewRequest(http.MethodPost, entry["url"].(string), bytes.NewReader([]byte(body)))
		for k, v := range entry["http_headers"].(map[string]string) {
			req.Header.Set(k, v)
		}
		if session == "stranger" {
			req.Header.Set("Authorization", "Bearer guess")
		}
		req.Header.Set(mcpSessionHeader, session)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return &http.Response{}, ""
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp, string(raw)
	}
	rows = func() []string {
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
	return b, post, rows
}

func toolCall(id int, thread, call string) string {
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{
		"name": "look", "arguments": map[string]any{"page": 1}, "_meta": map[string]any{"callId": call, "threadId": thread}}})
	return string(raw)
}

func TestToolMountServesCodexAndItsSubagents(t *testing.T) {
	var asked []string
	b, post, rows := mountedBridge(t, func(_ context.Context, p acp.McpOverAcpParams) (any, error) {
		asked = append(asked, p.SessionID+" "+p.ToolCallID)
		return map[string]any{"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "seen"}}}}, nil
	})
	if resp, _ := post("stranger", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without the token: %d", resp.StatusCode)
	}
	resp, _ := post("", `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if resp.Header.Get(mcpSessionHeader) == "" {
		t.Fatal("no MCP session: request ids of two clients could not be told apart")
	}
	if _, body := post("a", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); !strings.Contains(body, `"name":"look"`) || strings.Contains(body, `"type":"function"`) {
		t.Fatalf("tools/list: %s", body)
	}
	item := map[string]any{"type": "mcpToolCall", "server": mountedServerName, "tool": "look"}
	bt, ok := b.mountedTool("child", item)
	if !ok {
		t.Fatal("a sub-agent's call is the mount's")
	}
	// The call first, then its item/started: one row all the same.
	if _, body := post("a", toolCall(2, "child", "c1")); !strings.Contains(body, `"text":"seen"`) {
		t.Fatalf("tools/call: %s", body)
	}
	b.openMountedRow("child", "c1", bt, "{}")
	b.closeMountedRow("child", "c1", bt, item)
	// Codex refuses the next one itself.
	b.openMountedRow("root", "c2", bt, "{}")
	b.closeMountedRow("root", "c2", bt, map[string]any{"error": map[string]any{"message": "not allowed"}})
	want := []string{"tool_call in_progress c1  spawn1", "tool_call_update completed c1 seen spawn1", "tool_call in_progress c2", "tool_call_update failed c2 not allowed"}
	if got := rows(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("rows %q, want %q", got, want)
	}
	if len(asked) != 1 || asked[0] != "root c1" {
		t.Fatalf("the host was asked %v", asked)
	}
	if _, body := post("a", toolCall(3, "unknown", "c3")); !strings.Contains(body, `"isError":true`) {
		t.Fatalf("a thread nobody knows: %s", body)
	}
}

func TestToolMountCancel(t *testing.T) {
	started := make(chan struct{})
	_, post, rows := mountedBridge(t, func(ctx context.Context, _ acp.McpOverAcpParams) (any, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	done := make(chan string, 1)
	go func() { _, body := post("a", toolCall(7, "root", "c1")); done <- body }()
	<-started
	post("b", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`) // another client's request 7
	select {
	case body := <-done:
		t.Fatalf("cancelled by another client: %s", body)
	case <-time.After(100 * time.Millisecond):
	}
	post("a", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the call goes on")
	}
	if got := rows(); len(got) != 2 || got[1] != "tool_call_update failed c1 这次调用被停止了" {
		t.Fatalf("rows %q", got)
	}
}

// What a thread starts with, by who runs the tools.
func TestThreadConfigToolsAndSubagents(t *testing.T) {
	strip, _ := json.Marshal(threadConfigOverrides(threadConfigOptions{stripNative: true}))
	if !strings.Contains(string(strip), `"agents":{"enabled":false}`) || !strings.Contains(string(strip), `"shell_tool":false`) {
		t.Errorf("stripped: %s", strip)
	}
	keep, _ := json.Marshal(threadConfigOverrides(threadConfigOptions{toolMount: map[string]any{"url": "u"}, disabledMCPServers: []string{"mine"}}))
	if strings.Contains(string(keep), `"agents"`) || !strings.Contains(string(keep), `"mcp_servers":{"mine":{"enabled":false},"vantaloom":{"url":"u"}}`) ||
		!strings.Contains(string(keep), `"direct_only_tool_namespaces":["mcp__vantaloom"]`) {
		t.Errorf("own tools kept: %s", keep)
	}
	official, _ := json.Marshal(threadConfigOverrides(threadConfigOptions{official: true, officialMCP: map[string]any{"url": "u"}}))
	if string(official) != `{"mcp_servers":{"vantaloom":{"url":"u"}}}` {
		t.Errorf("official subscription: %s", official)
	}
}
