package bridge

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

// H2: a model Codex knows (its own catalog, model/list) keeps Codex's apply_patch and gets no Vantaloom file tools;
// any other model gets read / write / edit file; workspace tools other than those never go to a direct thread.
func TestDirectFileToolsOnlyForModelsCodexDoesNotKnow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s2bR, s2bW := io.Pipe()
	b2sR, b2sW := io.Pipe()
	b := &Bridge{codexPeer: acp.NewPeer(s2bR, b2sW)}
	server := acp.NewPeer(b2sR, s2bW)
	calls := 0
	server.Handle("model/list", func(_ context.Context, raw json.RawMessage) (any, error) {
		calls++
		var p struct {
			IncludeHidden bool `json:"includeHidden"`
		}
		_ = json.Unmarshal(raw, &p)
		if !p.IncludeHidden {
			t.Error("hidden models count as known too")
		}
		return map[string]any{"data": []map[string]any{{"id": "gpt-5.5", "model": "gpt-5.5"}, {"id": "codex-auto-review", "model": "codex-auto-review"}}}, nil
	})
	go func() { _ = b.codexPeer.Serve(ctx) }()
	go func() { _ = server.Serve(ctx) }()

	if !b.codexKnowsModel(ctx, directModelSlug("ch_1::gpt-5.5")) || !b.codexKnowsModel(ctx, "default") {
		t.Fatal("Codex's own models and its default are known")
	}
	if b.codexKnowsModel(ctx, directModelSlug("ch_1796742705693::deepseek-v4.1-flash-1017")) {
		t.Fatal("a model outside Codex's catalog is not known")
	}
	if calls != 1 {
		t.Fatalf("the catalog is asked once per app-server, asked %d times", calls)
	}

	specs := []map[string]any{
		{"name": "vantaloom_read_file"}, {"name": "vantaloom_write_file"}, {"name": "vantaloom_edit_file"},
		{"name": "vantaloom_exec"}, {"name": "vantaloom_grep"}, {"name": "vantaloom_whoami"},
	}
	names := func(in []map[string]any) []string {
		var out []string
		for _, s := range in {
			out = append(out, s["name"].(string))
		}
		return out
	}
	if got := names(directTrackTools(specs, true)); len(got) != 4 || got[3] != "vantaloom_whoami" {
		t.Fatalf("unknown model: %v", got)
	}
	if got := names(directTrackTools(specs, false)); len(got) != 1 || got[0] != "vantaloom_whoami" {
		t.Fatalf("known model: %v", got)
	}
}
