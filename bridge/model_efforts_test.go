package bridge

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

// L87: Codex's `model/list` (app-server v2 Model) gives each model supportedReasoningEfforts / defaultReasoningEffort;
// the bridge puts them on the model choice's `_meta` for the host, and passes a level Codex reported as it is.
func TestModelListEffortsRideTheModelChoices(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s2bR, s2bW := io.Pipe()
	b2sR, b2sW := io.Pipe()
	b := &Bridge{codexPeer: acp.NewPeer(s2bR, b2sW)}
	server := acp.NewPeer(b2sR, s2bW)
	// Shaped like codex-rs app-server-protocol v2 ModelListResponse.
	const reply = `{"data": [
	  {"id": "gpt-5.5", "model": "gpt-5.5", "displayName": "GPT-5.5", "description": "frontier", "hidden": false,
	   "supportedReasoningEfforts": [
	     {"reasoningEffort": "none", "description": "n"}, {"reasoningEffort": "low", "description": "l"},
	     {"reasoningEffort": "medium", "description": "m"}, {"reasoningEffort": "high", "description": "h"},
	     {"reasoningEffort": "xhigh", "description": "x"}, {"reasoningEffort": "max", "description": "mx"}],
	   "defaultReasoningEffort": "medium", "isDefault": true},
	  {"id": "gpt-5.5-mini", "model": "gpt-5.5-mini", "displayName": "mini", "description": "", "hidden": false,
	   "supportedReasoningEfforts": [{"reasoningEffort": "low", "description": ""}, {"reasoningEffort": "high", "description": ""}],
	   "defaultReasoningEffort": "high", "isDefault": false},
	  {"id": "plain", "model": "plain", "displayName": "Plain", "description": "", "hidden": false,
	   "supportedReasoningEfforts": [], "defaultReasoningEffort": "medium", "isDefault": false},
	  {"id": "old-codex", "model": "old-codex", "displayName": "Old", "description": "", "hidden": false, "isDefault": false}
	], "nextCursor": null}`
	server.Handle("model/list", func(context.Context, json.RawMessage) (any, error) {
		return json.RawMessage(reply), nil
	})
	go func() { _ = b.codexPeer.Serve(ctx) }()
	go func() { _ = server.Serve(ctx) }()

	opts := b.fetchCodexModelConfigOptions(ctx, "")
	raw, err := json.Marshal(acp.SessionNewResult{SessionID: "t", ConfigOptions: opts})
	if err != nil {
		t.Fatal(err)
	}
	var wire acp.SessionNewResult
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	models := acp.ExtractDiscoveredModels(wire)
	if len(models) != 4 {
		t.Fatalf("models: %+v", models)
	}
	if m := models[0]; !m.EffortsReported || !slices.Equal(m.Efforts, []string{"none", "low", "medium", "high", "xhigh", "max"}) || m.DefaultEffort != "medium" || !m.IsDefault {
		t.Fatalf("gpt-5.5: %+v", m)
	}
	if m := models[1]; !slices.Equal(m.Efforts, []string{"low", "high"}) || m.DefaultEffort != "high" {
		t.Fatalf("mini: %+v", m)
	}
	if m := models[2]; !m.EffortsReported || len(m.Efforts) != 0 || m.DefaultEffort != "" {
		t.Fatalf("an empty list = reported, no levels: %+v", m)
	}
	if m := models[3]; m.EffortsReported {
		t.Fatalf("a Codex without the field says nothing: %+v", m)
	}

	// Levels Codex reported go as they are; others keep the old mapping.
	for in, want := range map[string]string{"max": "max", "none": "none", "XHigh": "xhigh", "medium": "medium", "minimal": "minimal", "default": "", "bogus": ""} {
		if got := b.codexEffort(in); got != want {
			t.Fatalf("codexEffort(%q) = %q, want %q", in, got, want)
		}
	}
	unlisted := &Bridge{}
	if got := unlisted.codexEffort("max"); got != "xhigh" {
		t.Fatalf("without a model/list report max still maps to xhigh, got %q", got)
	}
	if got := unlisted.codexEffort("none"); got != "" {
		t.Fatalf("without a model/list report none is no effort, got %q", got)
	}
}
