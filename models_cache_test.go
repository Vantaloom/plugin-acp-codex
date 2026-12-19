package main

import (
	"slices"
	"testing"
)

// L87: Codex's own models_cache.json (codex-rs ModelInfo) carries each model's supported_reasoning_levels and
// default_reasoning_level; the adapter's cached model list keeps them.
func TestCodexModelsFromCacheKeepsReasoningLevels(t *testing.T) {
	raw := []byte(`{"fetched_at": "2026-12-17T00:00:00Z", "models": [
	  {"slug": "gpt-5.5", "display_name": "GPT-5.5", "description": "frontier",
	   "default_reasoning_level": "medium",
	   "supported_reasoning_levels": [{"effort": "low", "description": "l"}, {"effort": "medium", "description": "m"},
	                                  {"effort": "high", "description": "h"}, {"effort": "xhigh", "description": "x"}]},
	  {"slug": "plain", "display_name": "Plain", "supported_reasoning_levels": []},
	  {"slug": "legacy", "display_name": "Legacy"}
	]}`)
	got := codexModelsFromCache(raw)
	if len(got) != 3 {
		t.Fatalf("models: %+v", got)
	}
	if m := got[0]; !m.GetEffortsReported() || !slices.Equal(m.GetSupportedEfforts(), []string{"low", "medium", "high", "xhigh"}) || m.GetDefaultEffort() != "medium" {
		t.Fatalf("gpt-5.5: %+v", m)
	}
	if m := got[1]; !m.GetEffortsReported() || len(m.GetSupportedEfforts()) != 0 {
		t.Fatalf("an empty list = reported, no levels: %+v", m)
	}
	if m := got[2]; m.GetEffortsReported() {
		t.Fatalf("no field = not reported: %+v", m)
	}
}
