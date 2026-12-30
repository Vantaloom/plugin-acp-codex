package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/pelletier/go-toml/v2"
	"vantaloom.dev/plugins/acp-codex/bridge"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

func TestPirtenLaunch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	bin := filepath.Join(t.TempDir(), "codex.exe")
	if err := os.WriteFile(bin, []byte("stub"), 0755); err != nil {
		t.Fatal(err)
	}
	req := &acphostv1.PrepareLaunchRequest{
		TrackMode: acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT, RuntimeDataDir: t.TempDir(),
		DirectBaseUrl: "https://api.pirten.com", DirectApiKey: "only-in-process",
		DirectHeaders: map[string]string{"X-Custom": "only-in-header"},
		UserOverride:  &acphostv1.RuntimeOverrideConfig{ExecutablePath: bin, ExtraEnv: map[string]string{bridge.DirectOptionsEnv: `{"websocket_connect_timeout_ms":9000}`}},
	}
	h := pirtenHandler{adapterkit.NewHandler(pirtenSpec())}
	desc, err := h.DescribeAdapter(context.Background(), connect.NewRequest(&acphostv1.DescribeAdapterRequest{}))
	if err != nil || desc.Msg.Runtime.DefaultTrackMode != req.TrackMode || desc.Msg.Runtime.SupportsGatewayOverride || desc.Msg.Runtime.SupportsOfficialSubscription {
		t.Fatal("Pirten must default to direct only")
	}
	req.TrackMode = acphostv1.AgentTrackMode_AGENT_TRACK_MODE_UNSPECIFIED
	res, err := h.PrepareLaunch(context.Background(), connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	plan := res.Msg.GetPlan()
	if slices.Contains(plan.GetMountExtraTools(), pluginWebSearchTool) || strings.Contains(plan.GetSessionNewMetaJson(), "only-in-") {
		t.Fatal("wrong native tools or unsafe metadata")
	}
	raw, err := os.ReadFile(filepath.Join(req.RuntimeDataDir, "codex-home", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := toml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "only-in-") || cfg["model_context_window"] != int64(400000) || cfg["model_auto_compact_token_limit"] != int64(360000) || cfg["web_search"] != "live" || cfg["model_reasoning_effort"] != "max" {
		t.Fatal("invalid private profile")
	}
	p := cfg["model_providers"].(map[string]any)["OpenAI"].(map[string]any)
	if p["supports_websockets"] != true || p["websocket_connect_timeout_ms"] != int64(9000) || p["requires_openai_auth"] != false || p["wire_api"] != "responses" {
		t.Fatal("wrong provider")
	}
	if _, err := os.Stat(filepath.Join(home, "config.toml")); !os.IsNotExist(err) {
		t.Fatal("modified user config")
	}
	for _, bad := range []string{"https://example.com", "https://api.pirten.com/v1/chat/completions"} {
		req.DirectBaseUrl = bad
		if _, err := h.PrepareLaunch(context.Background(), connect.NewRequest(req)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}
