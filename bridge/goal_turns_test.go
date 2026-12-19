package bridge

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// fakeCodexWire: a bridge between a fake host (records what it receives, in order) and a fake app-server (sends
// notifications, answers requests).
type fakeCodexWire struct {
	b         *Bridge
	appServer *acp.Peer
	host      *acp.Peer
	got       chan hostFrame
	mu        sync.Mutex
	steers    []map[string]any
}

type hostFrame struct {
	method string
	params map[string]any
}

func newFakeCodexWire(t *testing.T) *fakeCodexWire {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	acpInR, acpInW := io.Pipe()
	acpOutR, acpOutW := io.Pipe()
	codexS2BR, codexS2BW := io.Pipe()
	codexB2SR, codexB2SW := io.Pipe()
	t.Cleanup(func() { _ = acpInW.Close(); _ = acpOutW.Close(); _ = codexS2BW.Close(); _ = codexB2SW.Close() })

	w := &fakeCodexWire{got: make(chan hostFrame, 64)}
	w.b = New(acpInR, acpOutW, Options{})
	w.b.codexOnce.Do(func() {
		w.b.codexPeer = acp.NewPeer(codexS2BR, codexB2SW)
		w.b.registerCodexServerCallbacks()
	})
	go func() { _ = w.b.codexPeer.Serve(ctx) }()
	go func() { _ = w.b.ServeACP(ctx) }()

	w.appServer = acp.NewPeer(codexB2SR, codexS2BW)
	w.appServer.Handle("turn/steer", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		w.mu.Lock()
		w.steers = append(w.steers, p)
		w.mu.Unlock()
		return map[string]any{}, nil
	})
	go func() { _ = w.appServer.Serve(ctx) }()

	w.host = acp.NewPeer(acpOutR, acpInW)
	for _, m := range []string{acp.MethodSessionUpdate, acp.MethodVantaloomAgentTurnStarted, acp.MethodVantaloomAgentTurnEnded} {
		method := m
		w.host.OnNotify(method, func(_ context.Context, raw json.RawMessage) {
			var p map[string]any
			_ = json.Unmarshal(raw, &p)
			w.got <- hostFrame{method, p}
		})
	}
	w.host.Handle(acp.MethodVantaloomInboxTake, func(context.Context, json.RawMessage) (any, error) {
		return acp.InboxTakeResult{Text: "<system-reminder>\n也看下 lint\n</system-reminder>", Count: 1, TakeID: "take-1"}, nil
	})
	go func() { _ = w.host.Serve(ctx) }()
	return w
}

func (w *fakeCodexWire) codexSends(t *testing.T, method string, params any) {
	t.Helper()
	if err := w.appServer.Notify(method, params); err != nil {
		t.Fatal(err)
	}
}

func (w *fakeCodexWire) next(t *testing.T) hostFrame {
	t.Helper()
	select {
	case f := <-w.got:
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("the host received nothing")
		return hostFrame{}
	}
}

func (w *fakeCodexWire) nextUpdate(t *testing.T) map[string]any {
	t.Helper()
	f := w.next(t)
	if f.method != acp.MethodSessionUpdate {
		t.Fatalf("want a session/update, got %s %v", f.method, f.params)
	}
	u, _ := f.params["update"].(map[string]any)
	return u
}

func metaTool(u map[string]any) string {
	m, _ := u["_meta"].(map[string]any)
	s, _ := m["toolName"].(string)
	return s
}

// Two thread/goal/updated in the same turn report one goal row: a tool_call, then a tool_call_update of the same id.
func TestGoalUpdatedEmitsGoalSnapshotInPlace(t *testing.T) {
	w := newFakeCodexWire(t)
	w.b.mu.Lock()
	w.b.sessions["th-1"] = &bridgedSession{threadID: "th-1", activeTurn: &turnWaiter{turnID: "t-1", doneCh: make(chan turnResult, 1)}}
	w.b.mu.Unlock()

	goal := map[string]any{"threadId": "th-1", "objective": "把测试修绿", "status": "active", "tokenBudget": 50000, "tokensUsed": 1200, "timeUsedSeconds": 30, "createdAt": 1, "updatedAt": 2}
	w.codexSends(t, "thread/goal/updated", map[string]any{"threadId": "th-1", "turnId": "t-1", "goal": goal})
	first := w.nextUpdate(t)
	goal["status"], goal["tokensUsed"] = "budgetLimited", 50000
	w.codexSends(t, "thread/goal/updated", map[string]any{"threadId": "th-1", "turnId": "t-1", "goal": goal})
	second := w.nextUpdate(t)

	if first["sessionUpdate"] != "tool_call" || second["sessionUpdate"] != "tool_call_update" || first["toolCallId"] != second["toolCallId"] {
		t.Fatalf("goal rows: %v / %v", first, second)
	}
	if metaTool(first) != acp.GoalToolName || first["status"] != "completed" {
		t.Fatalf("first: %v", first)
	}
	in, _ := second["rawInput"].(map[string]any)
	if in["status"] != acp.GoalStatusBudgetLimited || in["objective"] != "把测试修绿" || in["tokenBudget"] != float64(50000) || in["tokensUsed"] != float64(50000) {
		t.Fatalf("snapshot: %v", in)
	}

	w.codexSends(t, "thread/goal/cleared", map[string]any{"threadId": "th-1"})
	cleared := w.nextUpdate(t)
	if in, _ := cleared["rawInput"].(map[string]any); in["status"] != acp.GoalStatusCleared || in["objective"] != "把测试修绿" {
		t.Fatalf("cleared: %v", cleared)
	}
}

// A turn Codex starts while no turn of the bridge's own runs (goal continuation) is reported as the agent's turn; its
// items reach the host inside it; interjections steer into it; its end is reported.
func TestTurnStartedWithoutActiveTurnEmitsAgentStarted(t *testing.T) {
	w := newFakeCodexWire(t)
	w.b.clientInbox.Store(true)
	sess := &bridgedSession{threadID: "th-1"}
	w.b.mu.Lock()
	w.b.sessions["th-1"] = sess
	w.b.mu.Unlock()

	w.codexSends(t, "thread/goal/updated", map[string]any{"threadId": "th-1", "goal": map[string]any{"objective": "发布 0.3", "status": "active", "tokensUsed": 10, "timeUsedSeconds": 1}})
	_ = w.nextUpdate(t) // the goal snapshot (dropped by a host with no turn running)

	w.codexSends(t, "turn/started", map[string]any{"threadId": "th-1", "turn": map[string]any{"id": "t-9"}})
	started := w.next(t)
	if started.method != acp.MethodVantaloomAgentTurnStarted || started.params["turnId"] != "t-9" ||
		started.params["trigger"] != acp.AgentTurnTriggerGoal || started.params["title"] != "发布 0.3" || started.params["sessionId"] != "th-1" {
		t.Fatalf("agentStarted: %+v", started)
	}

	w.codexSends(t, "item/started", map[string]any{"threadId": "th-1", "item": map[string]any{"type": "commandExecution", "id": "it-1", "command": "go test ./..."}})
	if u := w.nextUpdate(t); u["toolCallId"] != "it-1" {
		t.Fatalf("item: %v", u)
	}

	// TestSteerDuringExternalTurnUsesTurnSteer: an interjection goes into Codex's own turn.
	w.b.steerInboxAfterItem("th-1")
	w.mu.Lock()
	steers := append([]map[string]any(nil), w.steers...)
	w.mu.Unlock()
	if len(steers) != 1 || steers[0]["expectedTurnId"] != "t-9" {
		t.Fatalf("steer into the agent's own turn: %v", steers)
	}

	w.codexSends(t, "turn/completed", map[string]any{"threadId": "th-1", "turn": map[string]any{"id": "t-9", "status": "completed"}})
	ended := w.next(t)
	if ended.method != acp.MethodVantaloomAgentTurnEnded || ended.params["turnId"] != "t-9" || ended.params["stopReason"] != "end_turn" {
		t.Fatalf("agentEnded: %+v", ended)
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.activeTurn != nil {
		t.Fatal("the agent's turn must be over")
	}
}

// The bridge's own turn is never reported as the agent's; it is over the moment turn/completed arrives, so a goal turn
// right after it is the agent's.
func TestOwnTurnIsNotAnAgentTurn(t *testing.T) {
	w := newFakeCodexWire(t)
	own := &turnWaiter{doneCh: make(chan turnResult, 1)}
	sess := &bridgedSession{threadID: "th-1", activeTurn: own}
	w.b.mu.Lock()
	w.b.sessions["th-1"] = sess
	w.b.mu.Unlock()

	w.codexSends(t, "turn/started", map[string]any{"threadId": "th-1", "turn": map[string]any{"id": "t-1"}})
	w.codexSends(t, "turn/completed", map[string]any{"threadId": "th-1", "turn": map[string]any{"id": "t-1", "status": "completed"}})
	w.codexSends(t, "turn/started", map[string]any{"threadId": "th-1", "turn": map[string]any{"id": "t-2"}})
	f := w.next(t)
	if f.method != acp.MethodVantaloomAgentTurnStarted || f.params["turnId"] != "t-2" || f.params["trigger"] != acp.AgentTurnTriggerAgent {
		t.Fatalf("the turn after ours: %+v", f)
	}
	select {
	case res := <-own.doneCh:
		if res.status != "completed" || own.turnID != "t-1" {
			t.Fatalf("own turn: %+v %s", res, own.turnID)
		}
	default:
		t.Fatal("the bridge's own turn must still be answered")
	}
}
