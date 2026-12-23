package bridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// _vantaloom/session/inspect for Codex: its own instructions are never shown (official, untouched); what Vantaloom
// appended (developer instructions) is. Tools: the Vantaloom tools Codex was actually given (dynamic tools, under
// their host names so they can be switched off per conversation). Codex's built-in tools are not reported by the
// app-server, so they are not listed here. Skills: the app-server's skills/list for the session's folder; memory:
// the AGENTS.md files thread/start reported loading (instructionSources). Either one Codex did not report stays
// unknown.
func (b *Bridge) registerInspect() {
	b.acpPeer.Handle(acp.MethodVantaloomSessionInspect, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionInspectParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		s := b.lookupSession(p.SessionID)
		if s == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + p.SessionID}
		}
		res := acp.SessionInspectResult{Prompt: []acp.InspectPromptPart{{Label: "official", Visible: false}}}
		if strings.TrimSpace(s.devInstructions) != "" {
			res.Prompt = append(res.Prompt, acp.InspectPromptPart{Label: "append", Text: s.devInstructions, Visible: true})
		}
		for _, n := range s.offeredTools {
			name, desc, source := n, "", "mcp"
			if t, ok := s.tools[n]; ok {
				name, desc = t.Spec.Name, t.Spec.Description
				if t.session != nil {
					source = "native" // not a tool of the mount: the per-conversation switch does not reach it
				}
			}
			res.Tools = append(res.Tools, acp.InspectTool{Name: name, Description: desc, Source: source})
		}
		res.Memory = codexInstructionSources(s.instructionSources)
		res.Skills = b.codexSessionSkills(ctx, s.cwd)
		res.McpServers = b.codexMcpStatuses(ctx, s.threadID)
		return res, nil
	})
}

// codexMcpStatuses queries Codex app-server's `mcpServerStatus/list` for the thread's connected MCP servers (H12).
func (b *Bridge) codexMcpStatuses(ctx context.Context, threadID string) []acp.InspectMcpServer {
	if b.codexPeer == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var reply struct {
		Data []struct {
			Name       string                     `json:"name"`
			AuthStatus string                     `json:"authStatus"`
			Status     string                     `json:"status"`
			Error      string                     `json:"error"`
			Tools      map[string]json.RawMessage `json:"tools"`
		} `json:"data"`
	}
	if err := b.codexPeer.Call(cctx, "mcpServerStatus/list", map[string]any{"threadId": threadID}, &reply); err != nil {
		return nil
	}
	var out []acp.InspectMcpServer
	for _, srv := range reply.Data {
		name := strings.TrimSpace(srv.Name)
		if name == "" {
			continue
		}
		st := "connected"
		switch {
		case strings.TrimSpace(srv.Error) != "":
			st = "failed"
		case strings.EqualFold(srv.AuthStatus, "notLoggedIn") || strings.EqualFold(srv.AuthStatus, "needsAuth"):
			st = "needs-auth"
		case strings.EqualFold(srv.Status, "pending") || strings.EqualFold(srv.Status, "connecting"):
			st = "pending"
		case strings.EqualFold(srv.Status, "failed") || strings.EqualFold(srv.Status, "error"):
			st = "failed"
		}
		out = append(out, acp.InspectMcpServer{
			Name:      name,
			Status:    st,
			ToolCount: len(srv.Tools),
			Error:     strings.TrimSpace(srv.Error),
		})
	}
	return out
}

// codexInstructionSources maps thread/start's instructionSources: files under CODEX_HOME are the user's, the rest the
// project's.
func codexInstructionSources(paths *[]string) *acp.InspectContextList {
	if paths == nil {
		return nil
	}
	home := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	out := &acp.InspectContextList{Items: make([]acp.InspectContextItem, 0, len(*paths))}
	for _, p := range *paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		scope := "project"
		if home != "" && strings.HasPrefix(strings.ToLower(filepath.Clean(p)), strings.ToLower(filepath.Clean(home))+string(filepath.Separator)) {
			scope = "user"
		}
		out.Items = append(out.Items, acp.InspectContextItem{Kind: "instructions", Name: filepath.Base(p), Path: p, Scope: scope})
	}
	return out
}

// codexSessionSkills asks the app-server which skills apply to the session's folder (nil when it cannot tell).
func (b *Bridge) codexSessionSkills(ctx context.Context, cwd string) *acp.InspectContextList {
	skills, err := b.listCodexSkills(ctx, cwd)
	if err != nil {
		return nil
	}
	out := &acp.InspectContextList{Items: []acp.InspectContextItem{}}
	for _, sk := range skills {
		it := acp.InspectContextItem{Kind: "skill", Name: sk.Name, Path: sk.Path, Scope: sk.Scope, Description: sk.Description}
		if !sk.Enabled {
			it.Status = "disabled"
		}
		out.Items = append(out.Items, it)
	}
	return out
}
