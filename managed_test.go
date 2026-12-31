package main

import (
	"encoding/json"
	"os"
	"testing"
	"vantaloom.dev/plugins/acp-codex/bridge"
)

func TestManagedTextModel(t *testing.T) {
	cfg, err := bridge.NativeDirectConfig("http://127.0.0.1/v1", managedDirectOptions(true), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, set := cfg.Config["model_auto_compact_token_limit"]; set {
		t.Fatal("managed sessions must not supply an early compaction limit")
	}
	if err := configureManagedResponses(t.TempDir(), "selected", cfg, true); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(cfg.Config["model_catalog_json"].(string))
	if err != nil {
		t.Fatal(err)
	}
	var catalog struct {
		Models []struct {
			Modalities []string `json:"input_modalities"`
			Parallel   bool     `json:"supports_parallel_tool_calls"`
			Lite       bool     `json:"use_responses_lite"`
		}
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		t.Fatal(err)
	}
	model := catalog.Models[0]
	if len(model.Modalities) != 1 || model.Modalities[0] != "text" || !model.Parallel || model.Lite || cfg.Config["web_search"] != "live" || !cfg.NativeSearch() {
		t.Fatal("managed Responses model capabilities mismatch")
	}
}
