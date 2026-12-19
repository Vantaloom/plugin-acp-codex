package main

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vantaloom.dev/plugins/acp-codex/rollout"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp"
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
