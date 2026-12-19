package bridge

import "testing"

// H11: a direct endpoint that cannot run the hosted web_search starts its thread with web_search disabled; nothing
// else does.
func TestThreadConfigSwitchesOffNativeSearchOnlyWhenAsked(t *testing.T) {
	off := threadConfigOverrides(threadConfigOptions{nativeSearchOff: true})
	if off["web_search"] != "disabled" || off[codexUpdatePlanConfigKey] != true || off[codexWindowsSandboxConfigKey] != codexWindowsSandboxUnelevated {
		t.Fatalf("direct, not OpenAI: %v", off)
	}
	for _, o := range []threadConfigOptions{{}, {stripNative: true}, {official: true, officialMCP: map[string]any{"url": "http://x"}}} {
		if _, set := threadConfigOverrides(o)["web_search"]; set {
			t.Fatalf("%+v: web_search touched", o)
		}
	}
	if cfg := threadConfigOverrides(threadConfigOptions{official: true}); len(cfg) != 0 {
		t.Fatalf("official subscription without an MCP server: %v", cfg)
	}

	stripped := threadConfigOverrides(threadConfigOptions{
		official:           true,
		officialMCP:        map[string]any{"url": "http://127.0.0.1:8790/mcp"},
		disabledMCPServers: []string{"figma", "linear"},
		disabledSkillPaths: []string{`C:\Users\u\.codex\skills\s1\SKILL.md`},
	})
	mcps, _ := stripped["mcp_servers"].(map[string]any)
	if mcps["vantaloom"] == nil || mcps["figma"] == nil || mcps["linear"] == nil {
		t.Fatalf("expected vantaloom enabled alongside disabled user mcp_servers: %v", mcps)
	}
	skillsCfg, _ := stripped["skills"].(map[string]any)
	if skillsCfg == nil || skillsCfg["config"] == nil {
		t.Fatalf("expected skills.config path disables: %v", stripped)
	}
}
