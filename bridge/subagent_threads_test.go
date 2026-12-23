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

// A Codex sub-agent thread's updates reach the host on the caller's session, tagged with the spawn call; its own
// sub-agents fold into the same mirror; its turn ending ends the mirror; threads nobody spawned stay untouched.
func TestSubagentThreadsRouteToTheCallersSession(t *testing.T) {
	bridgeIn, clientOut := io.Pipe()
	clientIn, bridgeOut := io.Pipe()
	b := &Bridge{acpPeer: acp.NewPeer(bridgeIn, bridgeOut), sessions: map[string]*bridgedSession{"root": {threadID: "root"}}}
	client := acp.NewPeer(clientIn, clientOut)
	type got struct {
		session string
		update  map[string]any
	}
	updates := make(chan got, 8)
	client.OnNotify(acp.MethodSessionUpdate, func(_ context.Context, raw json.RawMessage) {
		var p struct {
			SessionID string         `json:"sessionId"`
			Update    map[string]any `json:"update"`
		}
		_ = json.Unmarshal(raw, &p)
		updates <- got{p.SessionID, p.Update}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = b.acpPeer.Serve(ctx) }()
	go func() { _ = client.Serve(ctx) }()
	next := func() got {
		t.Helper()
		select {
		case g := <-updates:
			return g
		case <-time.After(3 * time.Second):
			t.Fatal("no update")
			return got{}
		}
	}

	b.noteSpawnedAgents("root", "call_spawn", map[string]any{"tool": "spawnAgent", "receiverThreadIds": []any{"child"}})
	b.noteSpawnedAgents("child", "call_inner", map[string]any{"tool": "spawnAgent", "receiverThreadIds": []any{"grandchild"}})
	b.noteSpawnedAgents("root", "call_wait", map[string]any{"tool": "wait", "receiverThreadIds": []any{"child"}})

	for _, thread := range []string{"child", "grandchild"} {
		b.emitACPUpdate(thread, map[string]any{"sessionUpdate": "agent_message_chunk", "content": acp.TextBlock("hi"), "_meta": map[string]any{"x": 1}})
		g := next()
		meta, _ := g.update["_meta"].(map[string]any)
		if g.session != "root" || meta[acp.MetaParentToolCallID] != "call_spawn" || meta["x"] != float64(1) {
			t.Fatalf("%s update: session=%q meta=%v", thread, g.session, meta)
		}
	}
	b.emitACPUpdate("root", map[string]any{"sessionUpdate": "agent_message_chunk", "content": acp.TextBlock("own")})
	if g := next(); g.session != "root" || g.update["_meta"] != nil {
		t.Fatalf("the caller's own update is left alone: %+v", g)
	}
	if b.acpSessionFor("child") != "root" || b.acpSessionFor("root") != "root" || b.sessionForThread("child") == nil {
		t.Fatal("a sub-agent's requests belong to the caller's session")
	}

	if !b.markSubagentDelta("child", true) {
		t.Fatal("child is a sub-agent")
	}
	if saw, ok := b.takeSubagentDelta("child"); !ok || !saw {
		t.Fatal("streamed message is remembered once")
	}
	if saw, _ := b.takeSubagentDelta("child"); saw {
		t.Fatal("…and then cleared")
	}

	// Multi-agent v2 names its sub-agents in another item; started and completed of it are one row.
	activity := map[string]any{"kind": "started", "agentThreadId": "second", "agentPath": "/root/review_auth", "model": "m"}
	b.onSubagentActivity("root", "call_v2", activity)
	b.onSubagentActivity("root", "call_v2", activity)
	if g := next(); g.update["title"] != "review_auth" || g.update["toolCallId"] != "call_v2" {
		t.Fatalf("spawn row: %+v", g)
	}
	b.beginSubagentTurn("second", "turn1")
	if b.subagentOutput("second", "cmd", "one ") != "one " || b.subagentOutput("second", "cmd", "two") != "one two" {
		t.Fatal("a sub-agent's command output adds up")
	}
	if b.noteSubagentError("second", "HTTP 503", true) != 1 || b.noteSubagentError("second", "HTTP 503: overloaded", false) != 0 {
		t.Fatal("only what Codex tries again is a retry")
	}
	b.endSubagentTurn("second", "failed", "HTTP 503")
	said := next()
	content, _ := said.update["content"].(map[string]any)
	if text, _ := content["text"].(string); text != "\n\n出错了：HTTP 503: overloaded" {
		t.Fatalf("what went wrong: %+v", said)
	}
	end := next()
	if meta, _ := end.update["_meta"].(map[string]any); meta[acp.MetaSubagentEnded] != "failed" || meta[acp.MetaParentToolCallID] != "call_v2" {
		t.Fatalf("failed end: %+v", end)
	}

	if !b.endSubagentTurn("child", "interrupted", "") {
		t.Fatal("child turn end")
	}
	g := next()
	meta, _ := g.update["_meta"].(map[string]any)
	if g.session != "root" || meta[acp.MetaSubagentEnded] != "killed" || meta[acp.MetaParentToolCallID] != "call_spawn" {
		t.Fatalf("end update: %+v", g)
	}
	if b.endSubagentTurn("stranger", "completed", "") {
		t.Fatal("an unknown thread is no sub-agent")
	}
}

// A spawn row reads as its task (like Claude Code's Agent row shows its description); other calls keep the tool name.
func TestCollabCallTitle(t *testing.T) {
	b := &Bridge{}
	if got := b.collabCallTitle("spawnAgent", map[string]any{"prompt": "  List the Go modules\nthen stop"}); got != "List the Go modules" {
		t.Fatalf("spawn title = %q", got)
	}
	if got := b.collabCallTitle("spawnAgent", map[string]any{}); got != "spawnAgent" {
		t.Fatalf("spawn without a prompt = %q", got)
	}
	b.noteSpawnedAgents("root", "call_1", map[string]any{"tool": "spawnAgent", "prompt": "Count to 3", "receiverThreadIds": []any{"t1"}})
	b.noteSpawnedAgents("root", "call_2", map[string]any{"tool": "spawnAgent", "prompt": "Say hi", "receiverThreadIds": []any{"t2"}})
	if got := b.collabCallTitle("wait", map[string]any{"receiverThreadIds": []any{"t1", "t2"}}); got != "Count to 3、Say hi" {
		t.Fatalf("wait title = %q", got)
	}
	if got := b.collabCallTitle("wait", map[string]any{"receiverThreadIds": []any{"unknown"}}); got != "wait" {
		t.Fatalf("wait on an unknown agent = %q", got)
	}
}

func TestSubagentReports(t *testing.T) {
	b := New(strings.NewReader(""), io.Discard, Options{})
	b.sessions["root"] = &bridgedSession{threadID: "root"}
	b.addSubagent("root", "c1", "a1", "看前端", "")
	b.addSubagent("root", "c2", "a2", "看后端", "")
	states := map[string]any{"a1": map[string]any{"status": "completed", "message": "前端没问题"}, "a2": map[string]any{"status": "pendingInit", "message": nil}}
	if got := b.subagentReports(map[string]any{"receiverThreadIds": []any{"a2"}, "agentsStates": states}); got != "" {
		t.Errorf("just started: %q", got)
	}
	if got := b.subagentReports(map[string]any{"receiverThreadIds": []any{"a1"}, "agentsStates": states}); got != "前端没问题" {
		t.Errorf("one: %q", got)
	}
	if got := b.subagentReports(map[string]any{"receiverThreadIds": []any{"a1", "a2"}, "agentsStates": states}); got != "看前端：\n前端没问题" {
		t.Errorf("both: %q", got)
	}
}
