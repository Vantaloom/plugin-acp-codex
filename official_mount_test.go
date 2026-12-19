package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// G6: official subscription gets Vantaloom's MCP server as an mcp_servers entry and the conversation's skills as a
// skill root (copies), handed to the bridge; nothing of it on other tracks.
func TestCodexOfficialMount(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "codex.exe")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(t.TempDir(), "vtl-demo")
	if err := os.MkdirAll(skill, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: vtl-demo\ndescription: d\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := adapterkit.NewHandler(codexAdapterSpec())
	res, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
		TrackMode: acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION, RuntimeDataDir: t.TempDir(),
		UserOverride:    &acphostv1.RuntimeOverrideConfig{ExecutablePath: bin},
		HttpMcpEndpoint: &acphostv1.AcpMcpEndpoint{Url: "http://127.0.0.1:41990/mcp/s1", Headers: []*acphostv1.AcpMcpHeader{{Name: "X-Vtl", Value: "1"}}},
		SkillFolders:    []*acphostv1.SkillFolder{{Name: "vtl-demo", Dir: skill}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, kv := range res.Msg.GetPlan().GetEnv() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	if env["VTL_CODEX_MCP_URL"] != "http://127.0.0.1:41990/mcp/s1" || !strings.Contains(env["VTL_CODEX_MCP_HEADERS"], `"X-Vtl":"1"`) {
		t.Fatalf("MCP env: %v", env)
	}
	if _, err := os.Stat(filepath.Join(env["VTL_CODEX_SKILL_ROOT"], "vtl-demo", "SKILL.md")); err != nil {
		t.Fatalf("skill root: %v", err)
	}
}
