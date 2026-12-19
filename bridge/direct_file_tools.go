package bridge

import (
	"context"
	"strings"
	"time"
)

// H2 (user decision 2026-12-11): on a dedicated direct endpoint Codex keeps its own tools, and Codex edits files with
// apply_patch — which it gives only to the models it knows: every model of its own catalog has it, any other model
// (DeepSeek and the like behind the user's endpoint) falls back to model info without it and could only edit files by
// running commands. For such a model the bridge hands over Vantaloom's file tools (the mount lists them:
// launch plan mount_extra_tools). Which models Codex knows is what `model/list` returns before any thread is started
// (checked with codex 0.174: the bundled catalog, all with apply_patch; the direct provider is set per thread).

var directFileToolNames = []string{"vantaloom_read_file", "vantaloom_write_file", "vantaloom_edit_file"}

// DirectFileTools: the Vantaloom tools the direct-endpoint launch asks the mount for (launch plan mount_extra_tools).
func DirectFileTools() []string { return append([]string(nil), directFileToolNames...) }

func isDirectFileToolName(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, n := range directFileToolNames {
		if n == name {
			return true
		}
	}
	return false
}

// directTrackTools: the Vantaloom tools a direct-endpoint thread gets — not the workspace tools (Codex keeps its own),
// except the file tools when the model has no apply_patch.
func directTrackTools(specs []map[string]any, fileTools bool) []map[string]any {
	var out []map[string]any
	for _, ds := range specs {
		n, _ := ds["name"].(string)
		if !isBuiltinWorkspaceToolName(n) || (fileTools && isDirectFileToolName(n)) {
			out = append(out, ds)
		}
	}
	return out
}

// directModelSlug is the model's name as Codex sees it (a channel-qualified id "<channel>::<model>" loses its channel).
func directModelSlug(modelID string) string {
	modelID = strings.TrimSpace(modelID)
	if idx := strings.Index(modelID, "::"); idx >= 0 && idx+2 < len(modelID) {
		return modelID[idx+2:]
	}
	return modelID
}

// codexKnowsModel: the model is in Codex's own catalog (so it has apply_patch). An empty or "default" model is Codex's
// default, which it knows. A failed lookup counts as known — the file tools are an addition, never a replacement.
func (b *Bridge) codexKnowsModel(ctx context.Context, slug string) bool {
	slug = strings.TrimSpace(slug)
	if slug == "" || slug == "default" || b.codexPeer == nil {
		return true
	}
	known, err := b.codexCatalogSlugs(ctx)
	if err != nil {
		return true
	}
	return known[strings.ToLower(slug)]
}

// codexCatalogSlugs lists Codex's own models (hidden ones included), once per app-server.
func (b *Bridge) codexCatalogSlugs(ctx context.Context) (map[string]bool, error) {
	b.catalogMu.Lock()
	defer b.catalogMu.Unlock()
	if b.catalogSlugs != nil {
		return b.catalogSlugs, nil
	}
	cCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	known := map[string]bool{}
	cursor := ""
	for page := 0; page < 10; page++ {
		params := map[string]any{"includeHidden": true}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var res struct {
			Data []struct {
				ID    string `json:"id"`
				Model string `json:"model"`
			} `json:"data"`
			NextCursor *string `json:"nextCursor"`
		}
		if err := b.codexPeer.Call(cCtx, "model/list", params, &res); err != nil {
			return nil, err
		}
		for _, m := range res.Data {
			for _, v := range []string{m.Model, m.ID} {
				if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
					known[v] = true
				}
			}
		}
		if res.NextCursor == nil || *res.NextCursor == "" {
			break
		}
		cursor = *res.NextCursor
	}
	b.catalogSlugs = known
	return known, nil
}
