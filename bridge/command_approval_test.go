package bridge

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// L75: Codex's command approval reaches the host as a permission request it can recognise — the tool named in
// _meta.toolName and the command and folder as the call's input (the title alone is a bare command line) — and the
// host's reject comes back as Codex's "decline" (its approval answer has no room for a reason; the host steers the
// reason in through the inbox right after the declined item).
func TestCommandApprovalCarriesTheCommandAndDeclines(t *testing.T) {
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
	go func() { _ = appServer.Serve(ctx) }()

	host := acp.NewPeer(acpOutR, acpInW)
	asked := make(chan acp.RequestPermissionParams, 1)
	host.Handle(acp.MethodSessionRequestPermission, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.RequestPermissionParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		asked <- p
		return acp.RejectWithReason("reject_once", "[REJECTED] 危险反思后认为不应该执行：会发布到公网"), nil
	})
	go func() { _ = host.Serve(ctx) }()

	b.mu.Lock()
	b.sessions["th-1"] = &bridgedSession{threadID: "th-1", modeID: "auto", activeTurn: &turnWaiter{turnID: "t-1"}}
	b.mu.Unlock()

	var answer struct {
		Decision string `json:"decision"`
	}
	if err := appServer.Call(ctx, "item/commandExecution/requestApproval", map[string]any{
		"threadId": "th-1", "turnId": "t-1", "itemId": "item_7", "command": "npm publish --access public", "cwd": "D:/w",
	}, &answer); err != nil {
		t.Fatal(err)
	}
	if answer.Decision != "decline" {
		t.Fatalf("decision = %q", answer.Decision)
	}
	p := <-asked
	var in struct {
		Command string `json:"command"`
		Cwd     string `json:"cwd"`
	}
	_ = json.Unmarshal(p.ToolCall.RawInput, &in)
	if p.ToolCall.ToolCallID != "item_7" || p.ToolCall.Kind != "execute" || p.ToolCall.Meta["toolName"] != "exec_command" ||
		in.Command != "npm publish --access public" || in.Cwd != "D:/w" {
		t.Fatalf("permission request = %+v (input %+v)", p.ToolCall, in)
	}
}
