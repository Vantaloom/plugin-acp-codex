package bridge

import (
	"context"
	"encoding/json"
	"io"
	"testing"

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
