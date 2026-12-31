package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"vantaloom.dev/plugins/acp-codex/bridge"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// Sub-agent models for Codex's own multi-agent tools (E6 D, gateway track with Codex's own tools only — official
// subscription and direct mode are never touched). Environment adaptation: Codex's spawn_agent takes `model` / `reasoning_effort` and accepts
// only models of its model catalog, which it also lists in the tool's description ("Available model overrides"). The
// config key `model_catalog_json` (read at app-server startup) replaces that catalog, so the conversation's sub-agent
// models become exactly what spawn_agent offers.
//
// The model the thread starts on is left out of the catalog: Codex renders a thread's base instructions from its
// starting model's catalog entry, and only a model it does not know gets its built-in default prompt (as every
// gateway model has always had). A spawned sub-agent inherits the caller's base instructions, so the entries' own
// instructions are never used. Starting model as a sub-agent: spawn_agent without `model` (it inherits).

// codexReasoningEfforts are the effort values Codex's catalog accepts (protocol ReasoningEffort).
var codexReasoningEfforts = map[string]bool{
	"none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true, "ultra": true,
}

// codexFallbackContextWindow is Codex's own context window for a model it does not know (model_info_from_slug).
const codexFallbackContextWindow = 272_000

// codexSubagentCatalog is the catalog for the conversation's sub-agent models; nil = none to write.
func codexSubagentCatalog(models []*acphostv1.SubagentModelInfo, startModel string) map[string]any {
	startModel = strings.ToLower(strings.TrimSpace(startModel))
	var entries []map[string]any
	for _, m := range models {
		id := strings.TrimSpace(m.GetId())
		if id == "" || strings.ToLower(id) == startModel {
			continue
		}
		label := adapterkit.FirstNonEmpty(strings.TrimSpace(m.GetLabel()), id)
		var levels []map[string]any
		for _, e := range m.GetEfforts() {
			if e = strings.ToLower(strings.TrimSpace(e)); codexReasoningEfforts[e] {
				levels = append(levels, map[string]any{"effort": e, "description": e})
			}
		}
		var defaultLevel any
		if d := strings.ToLower(strings.TrimSpace(m.GetDefaultEffort())); codexReasoningEfforts[d] && hasEffort(levels, d) {
			defaultLevel = d
		} else if len(levels) > 0 {
			defaultLevel = levels[0]["effort"]
		}
		ctxWin := m.GetContextWindow()
		if ctxWin == 0 {
			ctxWin = codexFallbackContextWindow
		}
		if levels == nil {
			levels = []map[string]any{}
		}
		// Everything else as Codex gives a model it does not know (model_info_from_slug), so a sub-agent on one of
		// these behaves as one on the caller's model does.
		entries = append(entries, map[string]any{
			"slug":                             id,
			"display_name":                     label,
			"description":                      label,
			"default_reasoning_level":          defaultLevel,
			"supported_reasoning_levels":       levels,
			"shell_type":                       "unified_exec",
			"visibility":                       "list",
			"supported_in_api":                 true,
			"priority":                         99,
			"support_verbosity":                false,
			"truncation_policy":                map[string]any{"mode": "bytes", "limit": 10_000},
			"experimental_supported_tools":     []string{},
			"context_window":                   ctxWin,
			"max_context_window":               ctxWin,
			"effective_context_window_percent": 95,
			"base_instructions":                "",
		})
	}
	if len(entries) == 0 {
		return nil
	}
	return map[string]any{"models": entries}
}

func hasEffort(levels []map[string]any, e string) bool {
	for _, l := range levels {
		if l["effort"] == e {
			return true
		}
	}
	return false
}

// writeCodexSubagentCatalog writes the catalog and points the isolated CODEX_HOME's config.toml at it. ok=false:
// nothing to write (no sub-agent models, or only the starting model).
func writeCodexSubagentCatalog(codexHome string, req *acphostv1.PrepareLaunchRequest) (bool, error) {
	catalog := codexSubagentCatalog(req.GetSubagentModels(), req.GetModelId())
	if catalog == nil {
		return false, nil
	}
	raw, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		return false, fmt.Errorf("marshal codex sub-agent model catalog: %w", err)
	}
	catalogPath := filepath.Join(codexHome, "vantaloom-subagent-models.json")
	if err := adapterkit.WritePrivateFile(catalogPath, raw); err != nil {
		return false, fmt.Errorf("write codex sub-agent model catalog: %w", err)
	}
	// The home's config.toml already holds what the user set for Codex (shadow_home.go): the key is added to it.
	configPath := filepath.Join(codexHome, "config.toml")
	config := map[string]any{}
	switch doc, err := os.ReadFile(configPath); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, fmt.Errorf("read codex config.toml: %w", err)
	default:
		if err := toml.Unmarshal(doc, &config); err != nil {
			return false, fmt.Errorf("codex config.toml does not parse: %w", err)
		}
	}
	config["model_catalog_json"] = filepath.ToSlash(catalogPath)
	doc, err := toml.Marshal(config)
	if err != nil {
		return false, fmt.Errorf("marshal codex config.toml: %w", err)
	}
	if err := adapterkit.WritePrivateFile(configPath, doc); err != nil {
		return false, fmt.Errorf("write codex config.toml: %w", err)
	}
	return true, nil
}

// subagentModelsForBridge are the same models for a launch without Codex's own tools, whose sub-agents the host runs
// (bridge/host_subagents.go): spawn_subagent names them.
func subagentModelsForBridge(models []*acphostv1.SubagentModelInfo) []bridge.SubagentModel {
	var out []bridge.SubagentModel
	for _, m := range models {
		if id := strings.TrimSpace(m.GetId()); id != "" {
			out = append(out, bridge.SubagentModel{ID: id, Label: strings.TrimSpace(m.GetLabel()), Efforts: m.GetEfforts(), DefaultEffort: m.GetDefaultEffort()})
		}
	}
	return out
}

// Managed Responses delegates child sessions to the host. Keep the selected
// model's native tool settings if the CLI has cached its catalog.
func configureManagedResponses(home, model string, direct *bridge.DirectConfig, textOnly bool) error {
	if model == "" {
		return errors.New("managed Responses needs a selected model")
	}
	catalog := codexSubagentCatalog([]*acphostv1.SubagentModelInfo{{Id: model, Label: model, Efforts: []string{"low", "medium", "high", "xhigh"}, DefaultEffort: "medium"}}, "")
	var cached struct {
		Models []map[string]any `json:"models"`
	}
	if _, userHome, err := resolveUserAndCodexHome(); err == nil && userHome != "" {
		if data, err := os.ReadFile(filepath.Join(userHome, "models_cache.json")); err == nil && json.Unmarshal(data, &cached) == nil {
			for _, item := range cached.Models {
				if item["slug"] == model {
					catalog["models"] = []map[string]any{item}
					break
				}
			}
		}
	}
	entry := catalog["models"].([]map[string]any)[0]
	if textOnly {
		entry["input_modalities"] = []string{"text"}
		entry["supports_image_detail_original"] = false
	}
	entry["use_responses_lite"] = false
	entry["supports_parallel_tool_calls"] = true
	entry["context_window"] = 872000
	entry["max_context_window"] = 872000
	path := filepath.Join(home, "managed-models.json")
	data, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	if err := adapterkit.WritePrivateFile(path, data); err != nil {
		return err
	}
	direct.Config["model_catalog_json"] = filepath.ToSlash(path)
	features, _ := direct.Config["features"].(map[string]any)
	if features == nil {
		features = map[string]any{}
	}
	features["multi_agent"] = false
	features["multi_agent_v2"] = false
	direct.Config["features"] = features
	return nil
}
func managedDirectOptions(nativeSearch bool) string {
	options := map[string]any{
		"model_context_window": 872000,
		"supports_websockets":  false, "stream_max_retries": 0, "request_max_retries": 0,
		"api_key_model_discovery": false, "image_generation": false,
	}
	if nativeSearch {
		options["web_search"] = "live"
	}
	raw, _ := json.Marshal(options)
	return string(raw)
}
