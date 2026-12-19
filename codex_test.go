package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"vantaloom.dev/plugins/acp-codex/bridge"
	"vantaloom.dev/plugins/acp-codex/rollout"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/acp/adapterkit"
	"vantaloom.dev/sdk/go/proc"
)

func countJSONLFiles(dir string) int {
	count := 0
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl") {
			count++
		}
		return nil
	})
	return count
}

func resolveLocalCodexBin() (string, bool) {
	return proc.ResolveExecutable("codex")
}

func TestCodexRolloutImportExportAndLiveThreadResume(t *testing.T) {
	tmpDir := t.TempDir()
	samplePath := filepath.Join(tmpDir, "rollout-2026-12-07T10-00-00-01a23bcd-36b3-7c32-ae11-8eb442c840a4.jsonl")

	// Realistic Codex 0.172.0 rollout containing developer + synthetic `# AGENTS.md instructions` preamble + 2 real rounds
	sampleLines := []string{
		`{"timestamp":"2026-12-07T10:00:00.000Z","ordinal":0,"type":"session_meta","payload":{"id":"01a23bcd-36b3-7c32-ae11-8eb442c840a4","session_id":"01a23bcd-36b3-7c32-ae11-8eb442c840a4","cwd":"D:\\Projects\\Demo","history_mode":"legacy"}}`,
		`{"timestamp":"2026-12-07T10:00:01.000Z","ordinal":1,"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"<skills_instructions>internal</skills_instructions>"}]}}`,
		`{"timestamp":"2026-12-07T10:00:01.100Z","ordinal":2,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for D:\\Projects\\Demo\n<INSTRUCTIONS>do not import as user prompt</INSTRUCTIONS>"}]}}`,
		`{"timestamp":"2026-12-07T10:00:02.000Z","ordinal":3,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Inspect main.go and summarize."}],"internal_chat_message_metadata_passthrough":{"content_item_metadata":[{"provenance":{"type":"user"}}]}}}`,
		`{"timestamp":"2026-12-07T10:00:02.500Z","ordinal":4,"type":"event_msg","payload":{"type":"agent_reasoning","text":"Reading main.go first."}}`,
		`{"timestamp":"2026-12-07T10:00:03.000Z","ordinal":5,"type":"response_item","payload":{"type":"function_call","call_id":"call_r1","name":"vantaloom_read_file","arguments":"{\"path\":\"main.go\"}"}}`,
		`{"timestamp":"2026-12-07T10:00:03.200Z","ordinal":6,"type":"response_item","payload":{"type":"function_call_output","call_id":"call_r1","output":"package main"}}`,
		`{"timestamp":"2026-12-07T10:00:04.000Z","ordinal":7,"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"main.go defines package main."}]}}`,
	}
	if err := os.WriteFile(samplePath, []byte(strings.Join(sampleLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sid, title, cwd, rounds, err := rollout.ImportCodexThread(rollout.StoreAt(tmpDir), samplePath)
	if err != nil {
		t.Fatalf("ImportCodexThread: %v", err)
	}
	if sid != "01a23bcd-36b3-7c32-ae11-8eb442c840a4" || cwd != `D:\Projects\Demo` {
		t.Fatalf("unexpected meta: sid=%q cwd=%q", sid, cwd)
	}
	if strings.Contains(title, "AGENTS.md") || len(rounds) != 1 {
		t.Fatalf("expected synthetic AGENTS.md filtered out (1 real round), got title=%q rounds=%d", title, len(rounds))
	}
	if len(rounds[0].GetItems()) != 4 {
		t.Fatalf("expected 4 items (user, thought, tool, assistant), got %+v", rounds[0].GetItems())
	}

	// Export a 3-turn multi-agent conversation (`vantaloom` -> `codex` -> `vantaloom`) back to Codex `.jsonl`
	exportedPath := filepath.Join(tmpDir, "exported-rollout.jsonl")
	multiAgentRounds := append(rounds,
		&acphostv1.CanonicalRound{
			RoundId:         "r-vtl-2",
			SourceRuntimeId: "vantaloom",
			Items: []*acphostv1.CanonicalTurnItem{
				{Kind: "user", Text: "Write version.txt"},
				{Kind: "thought", Text: "Writing version.txt via vantaloom_write_file."},
				{Kind: "tool", CallId: "call_w2", ToolName: "vantaloom_write_file", ArgumentsJson: `{"path":"version.txt","content":"3.2.0"}`, OutputText: "wrote 5 bytes"},
				{Kind: "assistant", Text: "Created version.txt with 3.2.0."},
			},
		},
	)
	expUUID, written, err := rollout.ExportCodexRollout(exportedPath, "conv-export-demo", tmpDir, multiAgentRounds)
	if err != nil || written == 0 {
		t.Fatalf("ExportCodexRollout failed: %v (written=%d)", err, written)
	}
	rawExport, _ := os.ReadFile(exportedPath)
	if !strings.Contains(string(rawExport), `"history_mode":"legacy"`) || strings.Contains(string(rawExport), `"type":"reasoning"`) {
		t.Fatalf("exported rollout violated legacy/no-synthetic-reasoning rules:\n%s", string(rawExport))
	}

	// Verify REAL installed `codex app-server` natively resumes our exported multi-agent `.jsonl` rollout!
	codexBin, ok := resolveLocalCodexBin()
	if !ok {
		t.Log("codex binary not found in PATH; skipping live thread/resume check")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inW.Close()
	defer outW.Close()

	bin, args := codexBin, []string{"app-server", "--stdio"}
	if strings.HasSuffix(strings.ToLower(bin), ".cmd") {
		bin = "cmd.exe"
		args = []string{"/d", "/s", "/c", codexBin, "app-server", "--stdio"}
	}
	mp, err := proc.Start(ctx, proc.Spec{
		Path:           bin,
		Args:           args,
		AllowBreakaway: false,
		Stdin:          inR,
		Stdout:         outW,
		Stderr:         io.Discard,
	})
	if err != nil {
		t.Fatalf("proc.Start codex app-server: %v", err)
	}
	defer mp.GracefulStop(300 * time.Millisecond)

	peer := acp.NewPeer(outR, inW)
	go func() { _ = peer.Serve(ctx) }()

	if err := peer.Call(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "vantaloom_export_verify", "title": "Vantaloom", "version": "3.2.0"},
		"capabilities": map[string]any{"experimentalApi": true},
	}, nil); err != nil {
		t.Fatalf("codex initialize: %v", err)
	}
	_ = peer.Notify("initialized", nil)

	var resumeRes struct {
		Thread struct {
			ID    string `json:"id"`
			Turns []any  `json:"turns"`
		} `json:"thread"`
	}
	if err := peer.Call(ctx, "thread/resume", map[string]any{
		"threadId": expUUID,
		"path":     exportedPath,
	}, &resumeRes); err != nil {
		t.Fatalf("codex thread/resume rejected exported rollout: %v", err)
	}
	if len(resumeRes.Thread.Turns) != 2 {
		t.Fatalf("expected codex thread/resume to reconstruct 2 turns from exported rollout, got %d turns", len(resumeRes.Thread.Turns))
	}
}

type harnessDynamicMock struct {
	called atomic.Int32
}

func (m *harnessDynamicMock) ListTools(_ context.Context, _ acp.ToolCallContext) ([]acp.ToolSpec, error) {
	return []acp.ToolSpec{
		{
			Name:        "vantaloom_read_file",
			Title:       "Read Workspace File",
			Description: "Read UTF-8 text from a workspace file",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
		},
	}, nil
}

func (m *harnessDynamicMock) CallTool(_ context.Context, _ acp.ToolCallContext, name string, args json.RawMessage) (acp.ToolCallResult, error) {
	m.called.Add(1)
	return acp.ToolCallResult{
		Content:   []acp.ContentBlock{acp.TextBlock("file-contents:SECRET-TOKEN-VTL-884 (" + name + ":" + string(args) + ")")},
		Locations: []acp.ToolCallLocation{{Path: "/workspace/note.txt", Line: 1}},
	}, nil
}

func TestLiveCodexAppServerBridgeZeroScatterRelayAndDynamicMCPTool(t *testing.T) {
	codexBin, ok := resolveLocalCodexBin()
	if !ok {
		t.Skip("codex binary not installed on this machine")
	}

	// Local mock OpenAI `/v1/responses` server verifying that real `codex.exe`:
	//  1) Receives Turn 1's relayed `Vantaloom Agent` context via `thread/inject_items`,
	//  2) Invokes Vantaloom's `vantaloom_read_file` dynamic tool over `MCP-over-ACP`,
	//  3) Streams the final assistant reply cleanly while writing 0 `.jsonl` files to `CODEX_HOME`!
	var reqCount atomic.Int32
	var sawRelayedTurn1 atomic.Bool
	var sawDynamicToolOutput atomic.Bool
	var sawUpdatePlanTool atomic.Bool

	mockResponsesSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		bodyStr := string(bodyBytes)
		step := reqCount.Add(1)

		if strings.Contains(bodyStr, "SECRET-TOKEN-VTL-884") && strings.Contains(bodyStr, "vantaloom_write_file") {
			sawRelayedTurn1.Store(true)
		}
		if strings.Contains(bodyStr, "file-contents:SECRET-TOKEN-VTL-884") {
			sawDynamicToolOutput.Store(true)
		}
		// E5: Codex's own checklist tool is switched on outside official subscription.
		if strings.Contains(bodyStr, `"name":"update_plan"`) {
			sawUpdatePlanTool.Store(true)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		writeSSE := func(evType string, payload any) {
			b, _ := json.Marshal(payload)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evType, string(b))
			if flusher != nil {
				flusher.Flush()
			}
		}

		respID := fmt.Sprintf("resp_live_%d", step)
		writeSSE("response.created", map[string]any{
			"type": "response.created",
			"response": map[string]any{
				"id":     respID,
				"status": "in_progress",
				"output": []any{},
			},
		})

		if step == 1 {
			fcItem := map[string]any{
				"id":        "fc_dyn_1",
				"type":      "function_call",
				"status":    "completed",
				"call_id":   "call_dyn_1",
				"name":      "vantaloom_read_file",
				"arguments": `{"path":"note.txt"}`,
			}
			writeSSE("response.output_item.added", map[string]any{
				"type":         "response.output_item.added",
				"output_index": 0,
				"item":         fcItem,
			})
			writeSSE("response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": 0,
				"item":         fcItem,
			})
			writeSSE("response.completed", map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id":     respID,
					"status": "completed",
					"output": []any{fcItem},
					"usage": map[string]any{
						"input_tokens":  100,
						"output_tokens": 20,
						"total_tokens":  120,
					},
				},
			})
			return
		}

		msgText := "Confirmed SECRET-TOKEN-VTL-884 from Turn 1 relay and vantaloom_read_file!"
		msgItem := map[string]any{
			"id":     "msg_final_1",
			"type":   "message",
			"role":   "assistant",
			"status": "completed",
			"content": []map[string]any{
				{"type": "output_text", "text": msgText, "annotations": []any{}},
			},
		}
		writeSSE("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": 0,
			"item": map[string]any{
				"id":      "msg_final_1",
				"type":    "message",
				"role":    "assistant",
				"status":  "in_progress",
				"content": []any{},
			},
		})
		writeSSE("response.output_text.delta", map[string]any{
			"type":          "response.output_text.delta",
			"item_id":       "msg_final_1",
			"output_index":  0,
			"content_index": 0,
			"delta":         msgText,
		})
		writeSSE("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": 0,
			"item":         msgItem,
		})
		writeSSE("response.completed", map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id":     respID,
				"status": "completed",
				"output": []any{msgItem},
				"usage": map[string]any{
					"input_tokens":  140,
					"output_tokens": 18,
					"total_tokens":  158,
				},
			},
		})
	}))
	defer mockResponsesSrv.Close()

	// Isolate `CODEX_HOME` into a clean temp dir so we can assert with 100% precision that 0 `.jsonl` or `.sqlite` session files are created!
	isolatedHome := filepath.Join(t.TempDir(), "codex-home")
	_ = os.MkdirAll(isolatedHome, 0o755)
	t.Setenv("CODEX_HOME", isolatedHome)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	// Prepare relayed Turn 1 items (written earlier by `Vantaloom Agent`)
	priorItems := rollout.CanonicalRoundsToResponseItems([]*acphostv1.CanonicalRound{
		{
			RoundId:         "r-vantaloom-1",
			SourceRuntimeId: "vantaloom",
			Items: []*acphostv1.CanonicalTurnItem{
				{Kind: "user", Text: "Write SECRET-TOKEN-VTL-884 into note.txt"},
				{Kind: "thought", Text: "Using vantaloom_write_file to save note.txt."},
				{Kind: "tool", CallId: "call_vtl_w1", ToolName: "vantaloom_write_file", ArgumentsJson: `{"path":"note.txt","content":"SECRET-TOKEN-VTL-884"}`, OutputText: "wrote 20 bytes"},
				{Kind: "assistant", Text: "Saved SECRET-TOKEN-VTL-884 to note.txt."},
			},
		},
	})
	rawPrior, _ := json.Marshal(priorItems)
	relayFile := filepath.Join(t.TempDir(), "relay-items.json")
	if err := os.WriteFile(relayFile, rawPrior, 0o600); err != nil {
		t.Fatal(err)
	}

	c2bR, c2bW := io.Pipe()
	b2cR, b2cW := io.Pipe()
	defer c2bW.Close()
	defer b2cW.Close()

	br := bridge.New(c2bR, b2cW, bridge.Options{
		CodexExecutablePath: codexBin,
		GatewayBaseURL:      mockResponsesSrv.URL,
		StripNativeTools:    true,
	})
	defer br.Close()

	go func() { _ = br.ServeACP(ctx) }()

	invoker := &harnessDynamicMock{}
	mcpBridge := acp.NewMCPBridge("vantaloom-harness", "3.2.0", invoker)
	defer mcpBridge.Close()
	acpSpec, _, setSess, unbind, err := mcpBridge.BindSession("conv-live-codex", "local")
	if err != nil {
		t.Fatal(err)
	}
	defer unbind()

	hostPeer := acp.NewPeer(b2cR, c2bW)
	mcpBridge.AttachPeer(hostPeer)

	var mu sync.Mutex
	var replyBuf bytes.Buffer
	toolDoneCount := 0
	hostPeer.OnNotify(acp.MethodSessionUpdate, func(_ context.Context, raw json.RawMessage) {
		u, err := acp.ParseSessionUpdate(raw)
		if err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch u.UpdateKind {
		case "agent_message_chunk":
			if u.Content != nil {
				replyBuf.WriteString(u.Content.Text)
			}
		case "tool_call_update":
			if u.Status == "completed" {
				toolDoneCount++
			}
		}
	})
	go func() { _ = hostPeer.Serve(ctx) }()

	var initRes acp.InitializeResult
	if err := hostPeer.Call(ctx, acp.MethodInitialize, acp.InitializeParams{
		ProtocolVersion:    acp.V1ProtocolVersion(),
		ClientInfo:         acp.PeerInfo{Name: "vantaloom-test", Version: "3.2.0"},
		ClientCapabilities: acp.DefaultV1ClientCapabilities(),
	}, &initRes); err != nil {
		t.Fatalf("ACP initialize against codex bridge failed: %v", err)
	}

	workDir := t.TempDir()
	var newRes acp.SessionNewResult
	if err := hostPeer.Call(ctx, acp.MethodSessionNew, acp.SessionNewParams{
		Cwd:        workDir,
		McpServers: []acp.McpServerSpec{acpSpec},
		Meta: map[string]any{
			"modelId":          "gpt-5.2-codex",
			"relayItemsFile":   relayFile,
			"stripNativeTools": true,
			"gatewayBaseUrl":   mockResponsesSrv.URL,
		},
	}, &newRes); err != nil {
		t.Fatalf("ACP session/new (ephemeral + thread/inject_items) failed: %v", err)
	}
	setSess(newRes.SessionID)

	var promptRes acp.SessionPromptResult
	if err := hostPeer.Call(ctx, acp.MethodSessionPrompt, acp.SessionPromptParams{
		SessionID: newRes.SessionID,
		Prompt:    []acp.ContentBlock{acp.TextBlock("Verify Turn 1's token by reading note.txt via vantaloom_read_file.")},
	}, &promptRes); err != nil {
		t.Fatalf("ACP session/prompt on live codex failed: %v", err)
	}

	if promptRes.StopReason != "end_turn" {
		t.Fatalf("expected end_turn, got %q", promptRes.StopReason)
	}
	if !sawRelayedTurn1.Load() {
		t.Fatal("live codex.exe request did NOT contain Turn 1's relayed Vantaloom Agent history!")
	}
	if invoker.called.Load() != 1 || !sawDynamicToolOutput.Load() {
		t.Fatalf("expected codex.exe to execute Vantaloom MCP-over-ACP dynamic tool once, called=%d sawOut=%v", invoker.called.Load(), sawDynamicToolOutput.Load())
	}

	if !sawUpdatePlanTool.Load() {
		t.Fatal("codex.exe was not offered its update_plan tool (tools.update_plan.enabled override)")
	}

	mu.Lock()
	reply := replyBuf.String()
	doneTools := toolDoneCount
	mu.Unlock()
	if !strings.Contains(reply, "Confirmed SECRET-TOKEN-VTL-884") || doneTools < 1 {
		t.Fatalf("unexpected codex reply=%q toolCompletions=%d", reply, doneTools)
	}

	// L75: a gateway thread persists — only into this launch's own CODEX_HOME (the shadow home, gone with the launch) —
	// because danger reflection forks it with thread/sample, which needs a persistent root thread. The official
	// subscription's threads stay ephemeral.
	if written := countJSONLFiles(filepath.Join(isolatedHome, "sessions")); written < 1 {
		t.Fatalf("expected the gateway thread's rollout inside the launch's CODEX_HOME/sessions, found %d", written)
	}
}

func TestCodexExportNoGetwdLeakAndModeBNoFakeDirectRelayKey(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "unbound-rollout.jsonl")
	_, _, err := rollout.ExportCodexRollout(dest, "conv-unbound", "", []*acphostv1.CanonicalRound{
		{
			RoundId: "r-1",
			Items:   []*acphostv1.CanonicalTurnItem{{Kind: "user", Text: "Hello"}},
		},
	})
	if err != nil {
		t.Fatalf("ExportCodexRollout empty cwd: %v", err)
	}
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	firstLine := strings.Split(string(raw), "\n")[0]
	if !strings.Contains(firstLine, `"cwd":""`) || !strings.Contains(firstLine, `"runtime_workspace_roots":[]`) {
		t.Fatalf("expected empty cwd to stay empty without leaking os.Getwd(), got %s", firstLine)
	}

	fakeWrapper := filepath.Join(t.TempDir(), "codex-acp.exe")
	if err := os.WriteFile(fakeWrapper, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := adapterkit.NewHandler(codexAdapterSpec())
	res, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
		TrackMode:      acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT,
		RuntimeDataDir: filepath.Join(t.TempDir(), "rt-codex"),
		DirectBaseUrl:  "https://relay.example.com/v1",
		DirectApiKey:   "",
		UserOverride: &acphostv1.RuntimeOverrideConfig{
			ExecutablePath: fakeWrapper,
		},
	}))
	if err != nil {
		t.Fatalf("PrepareLaunch codex-acp Mode B: %v", err)
	}
	for _, kv := range res.Msg.GetPlan().GetEnv() {
		if strings.Contains(kv, "direct-relay") {
			t.Fatalf("Mode B must NOT inject fake 'direct-relay' OPENAI_API_KEY: %q", kv)
		}
	}
}
