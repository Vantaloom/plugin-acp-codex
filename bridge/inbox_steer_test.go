package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// An interjection taken from the inbox whose turn/steer Codex refuses (the turn had just ended) goes back to the
// host — it must not stay "read" in the UI while Codex never saw it.
func TestRefusedSteerReturnsTheTake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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

	appServer := acp.NewPeer(codexB2SR, codexS2BW)
	appServer.Handle("turn/steer", func(context.Context, json.RawMessage) (any, error) {
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "expected turn t-1 is no longer active"}
	})
	go func() { _ = appServer.Serve(ctx) }()

	host := acp.NewPeer(acpOutR, acpInW)
	var mu sync.Mutex
	var returned []acp.InboxReturnParams
	host.Handle(acp.MethodVantaloomInboxTake, func(context.Context, json.RawMessage) (any, error) {
		return acp.InboxTakeResult{Text: "<system-reminder>\nreply GRAPE\n</system-reminder>", Count: 1, TakeID: "take-7"}, nil
	})
	host.Handle(acp.MethodVantaloomInboxReturn, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.InboxReturnParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		mu.Lock()
		returned = append(returned, p)
		mu.Unlock()
		return map[string]any{}, nil
	})
	go func() { _ = host.Serve(ctx) }()

	b.clientInbox.Store(true)
	b.mu.Lock()
	b.sessions["th-1"] = &bridgedSession{threadID: "th-1", activeTurn: &turnWaiter{turnID: "t-1"}}
	b.mu.Unlock()

	b.steerInboxAfterItem("th-1")

	mu.Lock()
	defer mu.Unlock()
	if len(returned) != 1 || returned[0].TakeID != "take-7" || returned[0].SessionID != "th-1" || returned[0].Reason == "" {
		t.Fatalf("returned = %+v; the refused take must go back to the host", returned)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("timed out")
	}
}
