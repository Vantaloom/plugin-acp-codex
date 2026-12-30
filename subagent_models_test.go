package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/pelletier/go-toml/v2"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// E6 D: Codex's spawn_agent offers exactly the conversation's sub-agent models (model_catalog_json): the starting
// model is left out (it keeps Codex's default prompt; a sub-agent inherits it by omitting `model`), efforts are the
// ones Codex knows, and the isolated CODEX_HOME's config.toml points at the catalog.
func TestCodexSubagentCatalog(t *testing.T) {
	home := t.TempDir()
	req := &acphostv1.PrepareLaunchRequest{
		ModelId: "ch1::main",
		SubagentModels: []*acphostv1.SubagentModelInfo{
			{Id: "ch1::main", Label: "Main · 渠道 1", Efforts: []string{"high"}},
			{Id: "ch2::small", Label: "Small · 渠道 2", Efforts: []string{"low", "high", "turbo"}, DefaultEffort: "high", ContextWindow: 128000},
			{Id: "ch3::plain", Label: "Plain · 渠道 3"},
		},
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_reasoning_summary = \"detailed\"\n[shell_environment_policy]\ninherit = \"core\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ok, err := writeCodexSubagentCatalog(home, req)
	if err != nil || !ok {
		t.Fatalf("write: ok=%v err=%v", ok, err)
	}
	doc, _ := os.ReadFile(filepath.Join(home, "config.toml"))
	var config map[string]any
	if err := toml.Unmarshal(doc, &config); err != nil {
		t.Fatal(err)
	}
	policy, _ := config["shell_environment_policy"].(map[string]any)
	if config["model_catalog_json"] != filepath.ToSlash(filepath.Join(home, "vantaloom-subagent-models.json")) ||
		config["model_reasoning_summary"] != "detailed" || policy["inherit"] != "core" {
		t.Fatalf("the catalog is added to what the user set: %s", doc)
	}
	raw, _ := os.ReadFile(filepath.Join(home, "vantaloom-subagent-models.json"))
	var cat struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(raw, &cat); err != nil {
		t.Fatal(err)
	}
	if len(cat.Models) != 2 || cat.Models[0]["slug"] != "ch2::small" || cat.Models[1]["slug"] != "ch3::plain" {
		t.Fatalf("catalog models: %v", cat.Models)
	}
	small := cat.Models[0]
	levels, _ := json.Marshal(small["supported_reasoning_levels"])
	if string(levels) != `[{"description":"low","effort":"low"},{"description":"high","effort":"high"}]` ||
		small["default_reasoning_level"] != "high" || small["context_window"] != float64(128000) || small["display_name"] != "Small · 渠道 2" {
		t.Fatalf("small entry: %v", small)
	}
	plain := cat.Models[1]
	if plain["default_reasoning_level"] != nil || plain["context_window"] != float64(codexFallbackContextWindow) {
		t.Fatalf("plain entry: %v", plain)
	}

	only := t.TempDir()
	if ok, err := writeCodexSubagentCatalog(only, &acphostv1.PrepareLaunchRequest{ModelId: "ch1::main",
		SubagentModels: []*acphostv1.SubagentModelInfo{{Id: "ch1::main"}}}); ok || err != nil {
		t.Fatalf("only the starting model: nothing to write, got ok=%v err=%v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(only, "config.toml")); err == nil {
		t.Fatal("no config.toml without a catalog")
	}
}

// G4: on the gateway track a written sub-agent catalog leaves the starting model out, so the plan asks for a restart
// when the main model changes; without a catalog the agent switches models in place.
func TestCodexCatalogAsksForRestartOnModelChange(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "codex.exe")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := adapterkit.NewHandler(codexAdapterSpec())
	strip := false
	launch := func(models []*acphostv1.SubagentModelInfo) *acphostv1.AcpLaunchPlan {
		t.Helper()
		res, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
			TrackMode: acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY, RuntimeDataDir: t.TempDir(),
			GatewayBaseUrl: "http://127.0.0.1:41990/v3/llm-proxy", ModelId: "ch1::main",
			UserOverride:   &acphostv1.RuntimeOverrideConfig{ExecutablePath: bin},
			SubagentModels: models, StripNativeTools: strip,
		}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.GetPlan()
	}
	if !launch([]*acphostv1.SubagentModelInfo{{Id: "ch2::small"}}).GetRestartOnModelChange() {
		t.Fatal("a catalog depends on the starting model")
	}
	if launch(nil).GetRestartOnModelChange() || launch([]*acphostv1.SubagentModelInfo{{Id: "ch1::main"}}).GetRestartOnModelChange() {
		t.Fatal("no catalog, no restart")
	}
	if launch(nil).GetDispatchesHostSubagents() {
		t.Fatal("with its own tools Codex dispatches its own sub-agents")
	}
	// Without Codex's own tools its sub-agents are off: the host's spawn_subagent names the models, in any order of models.
	strip = true
	plan := launch([]*acphostv1.SubagentModelInfo{{Id: "ch2::small", Label: "Small"}})
	if plan.GetRestartOnModelChange() || !plan.GetDispatchesHostSubagents() || !strings.Contains(plan.GetSessionNewMetaJson(), `"subagentModels":[{"id":"ch2::small","label":"Small"}]`) {
		t.Fatalf("stripped launch: restart=%v meta=%s", plan.GetRestartOnModelChange(), plan.GetSessionNewMetaJson())
	}
}

// The starting model's own window goes to the bridge, and a switch to another model restarts for its window.
func TestCodexGatewayModelWindow(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "codex.exe")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := adapterkit.NewHandler(codexAdapterSpec())
	for _, c := range []struct {
		start   string
		meta    string
		restart bool
	}{
		{"CH1::small", `"modelContextWindow":64000`, true},
		{"ch1::unknown", "", true}, // the one switched to has its own
	} {
		res, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
			TrackMode: acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY, RuntimeDataDir: t.TempDir(), StripNativeTools: true,
			GatewayBaseUrl: "http://127.0.0.1:41990/v3/llm-proxy", ModelId: c.start,
			UserOverride:       &acphostv1.RuntimeOverrideConfig{ExecutablePath: bin},
			ConversationModels: []*acphostv1.SubagentModelInfo{{Id: "ch1::small", ContextWindow: 64000}, {Id: "ch1::unknown"}},
		}))
		if err != nil {
			t.Fatal(err)
		}
		plan := res.Msg.GetPlan()
		meta := plan.GetSessionNewMetaJson()
		if plan.GetRestartOnModelChange() != c.restart || !strings.Contains(meta, c.meta) || (c.meta == "" && strings.Contains(meta, "modelContextWindow")) {
			t.Errorf("%s: restart=%v meta=%s", c.start, plan.GetRestartOnModelChange(), meta)
		}
	}
}

// H2: Codex on a direct endpoint asks the mount for Vantaloom's file tools too (the bridge hands them over only for a
// model Codex does not know) and restarts when the model changes; the gateway asks for nothing extra. H11
// (web_search_mount.go): the web search plugin's reader in every mode; its search where Codex's own cannot run.
func TestCodexDirectAsksForFileTools(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "codex.exe")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := adapterkit.NewHandler(codexAdapterSpec())
	res, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
		TrackMode: acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT, RuntimeDataDir: t.TempDir(),
		DirectBaseUrl: "https://relay.example.com/v1", ModelId: "deepseek-v4.1-flash-1017",
		UserOverride: &acphostv1.RuntimeOverrideConfig{ExecutablePath: bin, ExtraEnv: map[string]string{
			"VTL_CODEX_DIRECT_OPTIONS": `{"web_search":"live"}`,
			"VTL_ACP_DIRECT_OPTIONS":   `{"web_search":"disabled"}`,
		}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	plan := res.Msg.GetPlan()
	// With native search disabled the web plugin supplies both search and page reading.
	if !plan.GetCrossAgentToolsOnly() || len(plan.GetMountExtraTools()) != 5 || !plan.GetRestartOnModelChange() {
		t.Fatalf("direct plan: crossAgentOnly=%v extra=%v restart=%v", plan.GetCrossAgentToolsOnly(), plan.GetMountExtraTools(), plan.GetRestartOnModelChange())
	}
	gw, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
		TrackMode: acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY, RuntimeDataDir: t.TempDir(),
		GatewayBaseUrl: "http://127.0.0.1:41990/v3/llm-proxy", ModelId: "ch1::main",
		UserOverride: &acphostv1.RuntimeOverrideConfig{ExecutablePath: bin},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(gw.Msg.GetPlan().GetMountExtraTools()) != 0 {
		t.Fatal("the gateway mounts every tool already")
	}
	// H11: on the gateway Codex keeps its own web_search (the gateway runs it through the plugin).
	if omit := gw.Msg.GetPlan().GetMountOmitTools(); len(omit) != 1 || omit[0] != "vantaloom_web_search" {
		t.Fatalf("gateway omit: %v", omit)
	}
	var meta map[string]any
	_ = json.Unmarshal([]byte(plan.GetSessionNewMetaJson()), &meta)
	if meta["nativeWebSearchOff"] != true {
		t.Fatalf("direct: native web_search not switched off: %v", meta)
	}
	own, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
		TrackMode: acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT, RuntimeDataDir: t.TempDir(),
		DirectBaseUrl: "https://relay.example.com/v1", ModelId: "gpt-5.5",
		UserOverride: &acphostv1.RuntimeOverrideConfig{ExecutablePath: bin},
	}))
	if err != nil {
		t.Fatal(err)
	}
	meta = nil
	_ = json.Unmarshal([]byte(own.Msg.GetPlan().GetSessionNewMetaJson()), &meta)
	if extra := own.Msg.GetPlan().GetMountExtraTools(); len(extra) != 4 || extra[3] != "vantaloom_web_read" || meta["nativeWebSearchOff"] != nil {
		t.Fatalf("native direct keeps web_search, mounts the reader: extra=%v meta=%v", extra, meta)
	}
	official, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
		TrackMode: acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION, RuntimeDataDir: t.TempDir(),
		UserOverride: &acphostv1.RuntimeOverrideConfig{ExecutablePath: bin},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if extra := official.Msg.GetPlan().GetMountExtraTools(); len(extra) != 1 || extra[0] != "vantaloom_web_read" {
		t.Fatalf("official subscription mounts the reader: %v", extra)
	}
}
