package bridge

import "strings"

// threadConfigOptions: what decides a thread's config overrides (thread/start "config").
type threadConfigOptions struct {
	stripNative        bool           // Vantaloom runs commands: Codex's shell tool is off
	nativeSearchOff    bool           // a direct endpoint that cannot run the hosted web_search (H11)
	official           bool           // official subscription: left as the user's Codex has it, but for Vantaloom's MCP
	vtlLoopback        bool           // L99: VTL_SESSION_URL is bound; allow workspace-write sandbox loopback so `vtl` CLI works
	officialMCP        map[string]any // Vantaloom's MCP server in the official subscription (nil: none)
	toolMount          map[string]any // Vantaloom's tools as the thread's MCP server, inherited by its sub-agents (nil: none)
	contextWindow      uint64         // of the gateway model it starts on (0: not known, Codex assumes its own default)
	disabledSkillPaths []string       // H12: user SKILL.md paths disabled per-thread when synced into Vantaloom
	disabledMCPServers []string       // H12: user config.toml mcp_servers disabled per-thread when synced into Vantaloom
}

// SessionMetaContextWindow is the session/new `_meta` key for the context window of the model the thread starts on.
const SessionMetaContextWindow = "modelContextWindow"

// threadConfigOverrides is the config a thread starts with.
func threadConfigOverrides(o threadConfigOptions) map[string]any {
	cfg := map[string]any{}
	if o.stripNative {
		cfg["features"] = map[string]any{"shell_tool": false}
		cfg["agents"] = map[string]any{"enabled": false} // host_subagents.go
	}
	if o.contextWindow > 0 {
		// When Codex compacts by itself follows from it.
		cfg["model_context_window"] = o.contextWindow
	}
	if o.toolMount != nil {
		// For its own models Codex hides MCP tools behind a tool search; listed here they are offered like any other.
		cfg["features"] = map[string]any{"code_mode": map[string]any{"direct_only_tool_namespaces": []string{"mcp__" + mountedServerName}}}
	}
	if o.nativeSearchOff {
		// H11: a direct endpoint that is not OpenAI's API cannot run the hosted web_search; the mount carries the web
		// search plugin's tool instead.
		cfg["web_search"] = "disabled"
	}
	// Official subscription (G6) + H12 per-server native MCP stripping:
	// Codex merges thread `mcp_servers`, so each synced user server is explicitly set to `enabled = false` while
	// Vantaloom's own unified server stays enabled.
	if (o.official && o.officialMCP != nil) || o.toolMount != nil || len(o.disabledMCPServers) > 0 {
		mcps := map[string]any{}
		for _, n := range o.disabledMCPServers {
			n = strings.TrimSpace(n)
			if n != "" && n != "vantaloom" {
				mcps[n] = map[string]any{"enabled": false}
			}
		}
		if o.official && o.officialMCP != nil {
			mcps["vantaloom"] = o.officialMCP
		}
		if o.toolMount != nil {
			mcps[mountedServerName] = o.toolMount
		}
		if len(mcps) > 0 {
			cfg["mcp_servers"] = mcps
		}
	}
	if len(o.disabledSkillPaths) > 0 {
		var entries []map[string]any
		for _, p := range o.disabledSkillPaths {
			if p = strings.TrimSpace(p); p != "" {
				entries = append(entries, map[string]any{"path": p, "enabled": false})
			}
		}
		if len(entries) > 0 {
			cfg["skills"] = map[string]any{"config": entries}
		}
	}
	if !o.official {
		// Codex's own checklist tool is off by default (tools.update_plan.enabled, 0.17x); every other agent has one,
		// and its plan reaches the flow as turn/plan/updated (E5-tool-audit-should.md S3). Official subscription is
		// left as the user's Codex has it.
		cfg[codexUpdatePlanConfigKey] = true
		// L85 (12-17 user ruling): gateway / direct threads always use Codex's unelevated Windows sandbox, whatever the
		// user's config.toml says. The launch's shadow CODEX_HOME never has the elevated sandbox's one-time setup, so
		// "elevated" meant a UAC prompt on every launch (and approving it re-provisions the machine-wide sandbox
		// accounts under the user's own Codex). Approval here rests on Vantaloom's danger reflection, not on Codex's
		// sandbox. Ignored off Windows. Official subscription keeps the user's own setting.
		cfg[codexWindowsSandboxConfigKey] = codexWindowsSandboxUnelevated
		// L99: enable network_access inside Codex's workspace-write sandbox so `vtl` CLI can reach 127.0.0.1 VTL_SESSION_URL.
		cfg[codexSandboxWorkspaceWriteKey] = map[string]any{"network_access": true}
	} else if o.vtlLoopback {
		cfg[codexSandboxWorkspaceWriteKey] = map[string]any{"network_access": true}
	}
	return cfg
}

const (
	codexWindowsSandboxConfigKey  = "windows.sandbox"
	codexWindowsSandboxUnelevated = "unelevated"
	codexSandboxWorkspaceWriteKey = "sandbox_workspace_write"
)
