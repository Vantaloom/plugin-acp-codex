package bridge

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

func TestCodexNativeThreadRollback(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer c2sR.Close()
	defer c2sW.Close()
	defer s2cR.Close()
	defer s2cW.Close()

	clientPeer := acp.NewPeer(s2cR, c2sW)
	serverPeer := acp.NewPeer(c2sR, s2cW)

	var gotThreadID string
	var gotNumTurns int
	failNext := false
	serverPeer.Handle("thread/rollback", func(_ context.Context, raw json.RawMessage) (any, error) {
		if failNext {
			return nil, &acp.RPCError{Code: acp.CodeMethodNotFound, Message: "thread/rollback unsupported"}
		}
		var req struct {
			ThreadID string `json:"threadId"`
			NumTurns int    `json:"numTurns"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Fatalf("unmarshal thread/rollback: %v", err)
		}
		gotThreadID = req.ThreadID
		gotNumTurns = req.NumTurns
		return map[string]any{"thread": map[string]any{"id": req.ThreadID}}, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = clientPeer.Serve(ctx) }()
	go func() { _ = serverPeer.Serve(ctx) }()

	sess := &bridgedSession{
		threadID: "thr-native-1",
		roundIDs: []string{"r1", "r2", "r3"},
	}
	b := &Bridge{
		codexPeer: clientPeer,
		sessions:  map[string]*bridgedSession{"thr-native-1": sess},
	}

	raw, _ := json.Marshal(sessionRollbackParams{
		SessionID:       "thr-native-1",
		RoundID:         "r2",
		Inclusive:       true,
		RemainingRounds: 1,
		DroppedTurns:    2,
	})
	out, err := b.handleSessionRollback(ctx, raw)
	if err != nil {
		t.Fatalf("handleSessionRollback failed: %v", err)
	}
	res, ok := out.(sessionRollbackResult)
	if !ok || !res.Handled {
		t.Fatalf("expected Handled=true, got %+v", out)
	}
	if gotThreadID != "thr-native-1" || gotNumTurns != 2 {
		t.Fatalf("thread/rollback params = (%q, %d), want (thr-native-1, 2)", gotThreadID, gotNumTurns)
	}
	if len(sess.roundIDs) != 1 || sess.roundIDs[0] != "r1" {
		t.Fatalf("remaining roundIDs = %v, want [r1]", sess.roundIDs)
	}

	// Unsupported thread/rollback degrades cleanly to Handled=false.
	failNext = true
	raw2, _ := json.Marshal(sessionRollbackParams{
		SessionID:    "thr-native-1",
		RoundID:      "r1",
		Inclusive:    true,
		DroppedTurns: 1,
	})
	out2, err := b.handleSessionRollback(ctx, raw2)
	if err != nil {
		t.Fatalf("unexpected error on fallback: %v", err)
	}
	if res2, _ := out2.(sessionRollbackResult); res2.Handled {
		t.Fatalf("expected Handled=false when thread/rollback fails, got %+v", res2)
	}

	// Unknown roundId must fail closed (Handled=false) even when DroppedTurns > 0 (never blind-delete!).
	failNext = false
	gotThreadID = ""
	raw3, _ := json.Marshal(sessionRollbackParams{
		SessionID:    "thr-native-1",
		RoundID:      "r_not_in_thread",
		Inclusive:    true,
		DroppedTurns: 2,
	})
	out3, err := b.handleSessionRollback(ctx, raw3)
	if err != nil {
		t.Fatalf("unexpected error on unknown roundId: %v", err)
	}
	if res3, _ := out3.(sessionRollbackResult); res3.Handled || gotThreadID != "" {
		t.Fatalf("must NOT blind-call thread/rollback for unknown roundId: res=%+v gotThread=%q", res3, gotThreadID)
	}

	// After thread/compacted invalidates anchors, pre-compaction rollback must fail closed to cold restart.
	sess.invalidateRollbackAnchors()
	raw4, _ := json.Marshal(sessionRollbackParams{
		SessionID: "thr-native-1",
		RoundID:   "r1",
		Inclusive: true,
	})
	out4, err := b.handleSessionRollback(ctx, raw4)
	if err != nil {
		t.Fatalf("unexpected error after compaction invalidation: %v", err)
	}
	if res4, _ := out4.(sessionRollbackResult); res4.Handled {
		t.Fatalf("expected Handled=false after compaction invalidated anchors, got %+v", res4)
	}
}

// TestCodexFullACPTurnRollbackAndCompactionE2E runs a real multi-turn ACP -> Bridge -> fake codex app-server
// JSON-RPC loop: Turn 1 (r1) -> Turn 2 (r2) -> Failed Turn (r_fail, must NOT record anchor) ->
// Exclusive rollback to r2 (0-turn noop, Handled=true without calling thread/rollback) ->
// Inclusive rollback to r2 (calls thread/rollback numTurns=1) -> Turn 2' (r2_prime) ->
// thread/compacted notification -> rollback to r1 fails closed (Handled=false).
func TestCodexFullACPTurnRollbackAndCompactionE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	acpInR, acpInW := io.Pipe()
	acpOutR, acpOutW := io.Pipe()
	codexS2BR, codexS2BW := io.Pipe()
	codexB2SR, codexB2SW := io.Pipe()
	defer acpInW.Close()
	defer acpOutW.Close()
	defer codexS2BW.Close()
	defer codexB2SW.Close()

	b := New(acpInR, acpOutW, Options{})
	b.codexOnce.Do(func() {
		b.codexPeer = acp.NewPeer(codexS2BR, codexB2SW)
		b.registerCodexServerCallbacks()
	})
	go func() { _ = b.codexPeer.Serve(ctx) }()
	go func() { _ = b.ServeACP(ctx) }()

	codexServer := acp.NewPeer(codexB2SR, codexS2BW)
	var rbCalls []int
	turnSeq := 0
	codexServer.Handle("model/list", func(_ context.Context, _ json.RawMessage) (any, error) {
		return map[string]any{"data": []map[string]any{{"id": "gpt-5.2-codex", "isDefault": true}}}, nil
	})
	codexServer.Handle("thread/start", func(_ context.Context, _ json.RawMessage) (any, error) {
		return map[string]any{"thread": map[string]any{"id": "thr-e2e-1"}}, nil
	})
	codexServer.Handle("turn/start", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ThreadID string           `json:"threadId"`
			Input    []map[string]any `json:"input"`
		}
		_ = json.Unmarshal(raw, &p)
		turnSeq++
		tid := "turn-" + string(rune('0'+turnSeq))
		fail := false
		if len(p.Input) > 0 {
			if txt, _ := p.Input[0]["text"].(string); txt == "FAIL_TURN" {
				fail = true
			}
		}
		go func() {
			status := "completed"
			var errObj any
			if fail {
				status = "failed"
				errObj = map[string]any{"message": "simulated model failure"}
			}
			_ = codexServer.Notify("turn/completed", map[string]any{
				"threadId": p.ThreadID,
				"turn": map[string]any{
					"id":     tid,
					"status": status,
					"error":  errObj,
				},
			})
		}()
		return map[string]any{"turn": map[string]any{"id": tid}}, nil
	})
	codexServer.Handle("thread/rollback", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ThreadID string `json:"threadId"`
			NumTurns int    `json:"numTurns"`
		}
		_ = json.Unmarshal(raw, &p)
		rbCalls = append(rbCalls, p.NumTurns)
		return map[string]any{"thread": map[string]any{"id": p.ThreadID}}, nil
	})
	go func() { _ = codexServer.Serve(ctx) }()

	hostPeer := acp.NewPeer(acpOutR, acpInW)
	go func() { _ = hostPeer.Serve(ctx) }()

	var initRes acp.InitializeResult
	if err := hostPeer.Call(ctx, acp.MethodInitialize, acp.InitializeParams{ProtocolVersion: acp.V1ProtocolVersion()}, &initRes); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if !initRes.AgentCapabilities.SupportsRollback() {
		t.Fatal("expected Codex bridge to advertise rollback capability")
	}
	var newRes acp.SessionNewResult
	if err := hostPeer.Call(ctx, acp.MethodSessionNew, acp.SessionNewParams{Cwd: t.TempDir()}, &newRes); err != nil {
		t.Fatalf("session/new: %v", err)
	}
	sid := newRes.SessionID

	runTurn := func(roundID, text string) error {
		var pr acp.SessionPromptResult
		return hostPeer.Call(ctx, acp.MethodSessionPrompt, acp.SessionPromptParams{
			SessionID: sid,
			Prompt:    []acp.ContentBlock{acp.TextBlock(text)},
			Meta:      map[string]any{"roundId": roundID},
		}, &pr)
	}

	if err := runTurn("r1", "first"); err != nil {
		t.Fatalf("r1: %v", err)
	}
	if err := runTurn("r2", "second"); err != nil {
		t.Fatalf("r2: %v", err)
	}
	if err := runTurn("r_fail", "FAIL_TURN"); err == nil {
		t.Fatal("expected FAIL_TURN to return error")
	}

	// Exclusive rollback to latest round r2 -> 0-turn noop (Handled=true, no thread/rollback RPC).
	var rbNoop acp.SessionRollbackResult
	if err := hostPeer.Call(ctx, acp.MethodSessionRollback, acp.SessionRollbackParams{SessionID: sid, RoundID: "r2", Inclusive: false}, &rbNoop); err != nil || !rbNoop.Handled || len(rbCalls) != 0 {
		t.Fatalf("expected 0-turn noop Handled=true with 0 RPCs, got res=%+v err=%v calls=%v", rbNoop, err, rbCalls)
	}

	// Inclusive rollback to r2 -> thread/rollback(numTurns=1).
	var rbRes acp.SessionRollbackResult
	if err := hostPeer.Call(ctx, acp.MethodSessionRollback, acp.SessionRollbackParams{SessionID: sid, RoundID: "r2", Inclusive: true}, &rbRes); err != nil || !rbRes.Handled || len(rbCalls) != 1 || rbCalls[0] != 1 {
		t.Fatalf("expected thread/rollback(1), got res=%+v err=%v calls=%v", rbRes, err, rbCalls)
	}

	// Subsequent turn on the same live thread succeeds.
	if err := runTurn("r2_prime", "retry second"); err != nil {
		t.Fatalf("r2_prime: %v", err)
	}

	// thread/compacted notification invalidates anchors -> rollback fails closed (Handled=false).
	_ = codexServer.Notify("thread/compacted", map[string]any{"threadId": sid})
	sess := b.lookupSession(sid)
	for i := 0; i < 50; i++ {
		sess.mu.Lock()
		n := len(sess.roundIDs)
		sess.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var rbPC acp.SessionRollbackResult
	if err := hostPeer.Call(ctx, acp.MethodSessionRollback, acp.SessionRollbackParams{SessionID: sid, RoundID: "r1", Inclusive: true}, &rbPC); err != nil || rbPC.Handled {
		t.Fatalf("expected Handled=false after thread/compacted, got res=%+v err=%v", rbPC, err)
	}
}
