package bridge

import (
	"context"
	"encoding/json"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// Codex's own background commands (G7): exec_command keeps a command running in a background terminal when it does
// not finish in time. The app-server lists a thread's live background terminals (thread/backgroundTerminals/list,
// experimental) and terminates one (thread/backgroundTerminals/terminate); the bridge answers `_vantaloom/tasks/*`
// with them. Only live terminals are listed: one that ended is gone from Codex's list. Each names the command item that
// started it (itemId), matched in command_output.go: when it started, and its output for the tab (H8).

func (b *Bridge) registerTaskHandlers() {
	b.acpPeer.Handle(acp.MethodVantaloomTasksList, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.AgentTasksListParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sess := b.lookupSession(p.SessionID)
		if sess == nil || b.codexPeer == nil {
			return acp.AgentTasksListResult{}, nil
		}
		out := acp.AgentTasksListResult{Tasks: []acp.AgentTaskInfo{}}
		var cursor *string
		for page := 0; page < 20; page++ { // every page (Codex pages the list)
			var res struct {
				Data []struct {
					ItemID    string `json:"itemId"`
					ProcessID string `json:"processId"`
					Command   string `json:"command"`
				} `json:"data"`
				NextCursor *string `json:"nextCursor"`
			}
			params := map[string]any{"threadId": sess.threadID}
			if cursor != nil {
				params["cursor"] = *cursor
			}
			if err := b.codexPeer.Call(ctx, "thread/backgroundTerminals/list", params, &res); err != nil {
				return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "codex thread/backgroundTerminals/list: " + err.Error()}
			}
			for _, t := range res.Data {
				if strings.TrimSpace(t.ProcessID) == "" {
					continue
				}
				info := acp.AgentTaskInfo{ID: t.ProcessID, Command: strings.TrimSpace(t.Command), Kind: "terminal", Running: true}
				sess.mu.Lock()
				if c := sess.commandLog().forTerminal(t.ItemID, t.ProcessID); c != nil {
					info.StartedAtUnixMs, info.HasOutput = c.startedAtMs, true
				}
				sess.mu.Unlock()
				out.Tasks = append(out.Tasks, info)
			}
			if res.NextCursor == nil || *res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
		return out, nil
	})
	b.acpPeer.Handle(acp.MethodVantaloomTasksOutput, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.AgentTaskOutputParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sess := b.lookupSession(p.SessionID)
		if sess == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + p.SessionID}
		}
		sess.mu.Lock()
		defer sess.mu.Unlock()
		c := sess.commandLog().byProcess(p.TaskID)
		if c == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "这个后台终端的输出没有收到（它在这次连接之前就开始了）"}
		}
		text, truncated := c.tail(p.TailBytes)
		return acp.AgentTaskOutputResult{Text: text, Truncated: truncated}, nil
	})
	b.acpPeer.Handle(acp.MethodVantaloomTasksStop, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.AgentTasksStopParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sess := b.lookupSession(p.SessionID)
		if sess == nil || b.codexPeer == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + p.SessionID}
		}
		var res struct {
			Terminated bool `json:"terminated"`
		}
		if err := b.codexPeer.Call(ctx, "thread/backgroundTerminals/terminate", map[string]any{"threadId": sess.threadID, "processId": p.TaskID}, &res); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "codex thread/backgroundTerminals/terminate: " + err.Error()}
		}
		return acp.AgentTasksStopResult{Stopped: res.Terminated}, nil
	})
}
