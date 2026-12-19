package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// Official subscription (G6, user decision 2026-12-11): Codex gets Vantaloom's MCP server and the conversation's
// skills the way a user adds them — an `mcp_servers` entry (this thread's config only; ~/.codex is not written) and a
// skill root added with the app-server's `skills/extraRoots/set`. The prompt is not touched.
func applyCodexOfficialMount(req *acphostv1.PrepareLaunchRequest, draft *adapterkit.LaunchDraft) error {
	if ep := req.GetHttpMcpEndpoint(); ep != nil && strings.TrimSpace(ep.GetUrl()) != "" {
		headers := map[string]string{}
		for _, h := range ep.GetHeaders() {
			if strings.TrimSpace(h.GetName()) != "" {
				headers[h.GetName()] = h.GetValue()
			}
		}
		raw, err := json.Marshal(headers)
		if err != nil {
			return fmt.Errorf("marshal codex MCP headers: %w", err)
		}
		draft.Env = append(draft.Env, "VTL_CODEX_MCP_URL="+strings.TrimSpace(ep.GetUrl()), "VTL_CODEX_MCP_HEADERS="+string(raw))
	}
	if folders := req.GetSkillFolders(); len(folders) > 0 {
		rtDir := strings.TrimSpace(req.GetRuntimeDataDir())
		if rtDir == "" {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("runtime_data_dir is required to load Vantaloom's skills into codex"))
		}
		root := filepath.Join(rtDir, fmt.Sprintf("codex-skills-%d", time.Now().UnixNano()))
		if err := adapterkit.CopySkillFolders(folders, root); err != nil {
			return err
		}
		draft.Env = append(draft.Env, "VTL_CODEX_SKILL_ROOT="+root)
		draft.EphemeralCleanupPaths = append(draft.EphemeralCleanupPaths, root)
	}
	return nil
}
