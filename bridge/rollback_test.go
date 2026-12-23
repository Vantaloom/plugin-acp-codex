package bridge

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

func turnsOf(ids ...string) []threadTurn { // "round:turn", "round:" (never started), ":turn" (Codex's own)
	var out []threadTurn
	for _, id := range ids {
		for i := range id {
			if id[i] == ':' {
				out = append(out, threadTurn{roundID: id[:i], turnID: id[i+1:], external: i == 0})
				break
			}
		}
	}
	return out
}

// Which turn a rollback cuts at. Failed and stopped rounds are turns like any other.
func TestRollbackCut(t *testing.T) {
	turns := turnsOf("r1:t1", "r2:t2", "r2:t2b", "r3:", ":g1", ":g2", "r4:t4")
	for _, c := range []struct {
		name string
		p    acp.SessionRollbackParams
		want int
	}{
		{"drop a round and what follows", acp.SessionRollbackParams{RoundID: "r2", Inclusive: true}, 1},
		{"keep a round with two turns", acp.SessionRollbackParams{RoundID: "r2"}, 3},
		{"a round Codex never started", acp.SessionRollbackParams{RoundID: "r3", Inclusive: true}, 3},
		{"keep the last round", acp.SessionRollbackParams{RoundID: "r4"}, 7},
		{"a turn Codex started itself: the second", acp.SessionRollbackParams{RoundID: "agent-2", Inclusive: true, KeptRoundIDs: []string{"r1", "r2", "r3", "agent-1"}}, 5},
		{"a turn Codex started itself: the first", acp.SessionRollbackParams{RoundID: "agent-1", Inclusive: true, KeptRoundIDs: []string{"r1", "r2", "r3"}}, 4},
		{"more unknown rounds stay than Codex started", acp.SessionRollbackParams{RoundID: "agent-3", Inclusive: true, KeptRoundIDs: []string{"r3", "a", "b"}}, -1},
		{"a replayed round", acp.SessionRollbackParams{RoundID: "old", Inclusive: true, KeptRoundIDs: []string{"older"}}, -1},
		{"an unknown round behind a known one", acp.SessionRollbackParams{RoundID: "x", Inclusive: true, KeptRoundIDs: []string{"r1"}}, -1},
	} {
		s := &bridgedSession{turns: turns}
		if got := s.cutFor(c.p); got != c.want {
			t.Errorf("%s: cut at %d, want %d", c.name, got, c.want)
		}
	}
}

func TestCompactTurnBelongsToTheRoundBefore(t *testing.T) {
	s := &bridgedSession{turns: turnsOf("r1:t1")}
	s.noteCompactTurn("")
	s.mu.Lock()
	s.setRoundTurnLocked("c1")
	s.mu.Unlock()
	if got := s.cutFor(acp.SessionRollbackParams{RoundID: "r1"}); got != 2 {
		t.Fatalf("keeping r1 must keep the compaction the user ran after it, cut at %d", got)
	}
}

// TestCodexFullACPTurnRollbackAndCompactionE2E runs a real multi-turn ACP -> Bridge -> fake codex app-server
// JSON-RPC loop: r1 -> r2 -> a failed round -> rolling back to r2 drops the failed turn -> dropping r2 -> a new r2 -> a
// revert Codex refuses is an error, not "done".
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
	var reverts []string
	refuse := false
	turnSeq := 0
	codexServer.Handle("model/list", func(_ context.Context, _ json.RawMessage) (any, error) {
		return map[string]any{"data": []map[string]any{{"id": "gpt-5.2-codex", "isDefault": true}}}, nil
	})
	codexServer.Handle("thread/start", func(_ context.Context, _ json.RawMessage) (any, error) {
		return map[string]any{"thread": map[string]any{"id": "thr-e2e-1", "path": "before.jsonl"}}, nil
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
	codexServer.Handle("thread/revert", func(_ context.Context, raw json.RawMessage) (any, error) {
		if refuse {
			return nil, &acp.RPCError{Code: acp.CodeInvalidRequest, Message: "turn not found"}
		}
		var p struct {
			ThreadID     string `json:"threadId"`
			BeforeTurnID string `json:"beforeTurnId"`
		}
		_ = json.Unmarshal(raw, &p)
		reverts = append(reverts, p.BeforeTurnID)
		return map[string]any{"thread": map[string]any{"id": p.ThreadID, "path": "after.jsonl"}}, nil
	})
	go func() { _ = codexServer.Serve(ctx) }()

	hostPeer := acp.NewPeer(acpOutR, acpInW)
	go func() { _ = hostPeer.Serve(ctx) }()

	var initRes acp.InitializeResult
	if err := hostPeer.Call(ctx, acp.MethodInitialize, acp.InitializeParams{ProtocolVersion: acp.V1ProtocolVersion()}, &initRes); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if initRes.AgentCapabilities.SessionCapabilities["rollback"] == nil {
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

	rollback := func(round string, inclusive bool) (bool, error) {
		var res acp.SessionRollbackResult
		err := hostPeer.Call(ctx, acp.MethodSessionRollback, acp.SessionRollbackParams{SessionID: sid, RoundID: round, Inclusive: inclusive}, &res)
		return res.Handled, err
	}
	expect := func(step string, handled bool, err error, want ...string) {
		t.Helper()
		if err != nil || !handled || len(reverts) != len(want) || (len(want) > 0 && reverts[len(want)-1] != want[len(want)-1]) {
			t.Fatalf("%s: handled=%v err=%v reverts=%v, want %v", step, handled, err, reverts, want)
		}
	}

	ok, err := rollback("r2", false)
	expect("keep r2, drop the failed round", ok, err, "turn-3")
	ok, err = rollback("r2", false)
	expect("nothing left to drop", ok, err, "turn-3")
	ok, err = rollback("r2", true)
	expect("drop r2", ok, err, "turn-3", "turn-2")
	if sess := b.lookupSession(sid); sess.rolloutPath != "after.jsonl" || sess.lastTurnID != "turn-1" {
		t.Fatalf("after the revert: rollout %q, last turn %q", sess.rolloutPath, sess.lastTurnID)
	}
	if err := runTurn("r2_prime", "retry second"); err != nil {
		t.Fatalf("r2_prime: %v", err)
	}
	if ok, err := rollback("replayed", true); err != nil || ok {
		t.Fatalf("a round this thread does not have: handled=%v err=%v", ok, err)
	}
	refuse = true
	if ok, err := rollback("r1", true); err == nil || ok {
		t.Fatal("a refused revert must not count as handled")
	}
	refuse = false
	ok, err = rollback("r1", true)
	expect("the anchors survive a refused revert", ok, err, "turn-3", "turn-2", "turn-1")
}
