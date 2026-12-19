package bridge

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// H8: a background terminal is matched by its process id to the command item that started it — the panel gets its
// start time, and its output (Codex keeps streaming it after the turn ended) is there for the tab.
func TestCodexBackgroundTerminalOutputAndStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s2bR, s2bW := io.Pipe()
	b2sR, b2sW := io.Pipe()
	a2cR, a2cW := io.Pipe()
	c2aR, c2aW := io.Pipe()
	b := &Bridge{
		codexPeer: acp.NewPeer(s2bR, b2sW),
		acpPeer:   acp.NewPeer(c2aR, a2cW),
		sessions:  map[string]*bridgedSession{"t1": {threadID: "t1"}},
	}
	server := acp.NewPeer(b2sR, s2bW)
	client := acp.NewPeer(a2cR, c2aW)
	client.OnNotify(acp.MethodSessionUpdate, func(context.Context, json.RawMessage) {})
	server.Handle("thread/backgroundTerminals/list", func(context.Context, json.RawMessage) (any, error) {
		return map[string]any{"data": []map[string]any{{"itemId": "i1", "processId": "p7", "command": "npm run dev"}}}, nil
	})
	b.registerCodexServerCallbacks()
	b.registerTaskHandlers()
	for _, p := range []*acp.Peer{b.codexPeer, b.acpPeer, server, client} {
		go func() { _ = p.Serve(ctx) }()
	}

	before := time.Now().UnixMilli()
	// An item need not carry the terminal's process id: the list's itemId ties them.
	_ = server.Notify("item/started", map[string]any{"threadId": "t1", "item": map[string]any{"type": "commandExecution", "id": "i1", "command": "npm run dev"}})
	// The turn is over (no active turn): the terminal keeps printing.
	_ = server.Notify("item/commandExecution/outputDelta", map[string]any{"threadId": "t1", "itemId": "i1", "delta": "ready on :5173\r\n"})
	_ = server.Notify("item/commandExecution/outputDelta", map[string]any{"threadId": "t1", "itemId": "i1", "delta": "GET / 200\r\n"})

	deadline := time.Now().Add(3 * time.Second)
	var out acp.AgentTaskOutputResult
	for {
		var l acp.AgentTasksListResult
		_ = client.Call(ctx, acp.MethodVantaloomTasksList, acp.AgentTasksListParams{SessionID: "t1"}, &l)
		err := client.Call(ctx, acp.MethodVantaloomTasksOutput, acp.AgentTaskOutputParams{SessionID: "t1", TaskID: "p7"}, &out)
		if err == nil && strings.Contains(out.Text, "GET / 200") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("output: %+v %v", out, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if out.Text != "ready on :5173\nGET / 200\n" {
		t.Fatalf("output text %q", out.Text)
	}

	var list acp.AgentTasksListResult
	if err := client.Call(ctx, acp.MethodVantaloomTasksList, acp.AgentTasksListParams{SessionID: "t1"}, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Tasks) != 1 || !list.Tasks[0].HasOutput || list.Tasks[0].StartedAtUnixMs < before {
		t.Fatalf("list: %+v", list.Tasks)
	}

	// A terminal from before this connection: no output to show, said so.
	if err := client.Call(ctx, acp.MethodVantaloomTasksOutput, acp.AgentTaskOutputParams{SessionID: "t1", TaskID: "p-old"}, &out); err == nil {
		t.Fatal("unknown terminal must not read as empty output")
	}
}
