package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

func normalizeCodexEffort(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "minimal", "low", "medium", "high", "xhigh":
		return strings.ToLower(strings.TrimSpace(raw))
	case "max":
		return "xhigh"
	default:
		return ""
	}
}

func (b *Bridge) registerCodexServerCallbacks() {
	b.registerUserInput()

	// 1. Dynamic tool invocation (`item/tool/call`) -> forward straight to Vantaloom `core.harness` via `MCP-over-ACP`!
	b.codexPeer.Handle("item/tool/call", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ThreadID  string          `json:"threadId"`
			TurnID    string          `json:"turnId"`
			CallID    string          `json:"callId"`
			Tool      string          `json:"tool"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sess := b.sessionForThread(p.ThreadID)
		if sess == nil {
			return map[string]any{
				"contentItems": []map[string]any{{"type": "inputText", "text": "unknown threadId"}},
				"success":      false,
			}, nil
		}
		isSubagent := sess.threadID != p.ThreadID
		bt, ok := sess.tools[p.Tool]
		if !ok {
			return map[string]any{
				"contentItems": []map[string]any{{"type": "inputText", "text": "unknown dynamic tool: " + p.Tool}},
				"success":      false,
			}, nil
		}
		argsStr := strings.TrimSpace(string(p.Arguments))
		if argsStr == "" || argsStr == "null" {
			argsStr = "{}"
		}
		callID := p.CallID
		if callID == "" {
			callID = fmt.Sprintf("codex-dyn-%d", b.mcpSeq.Add(1))
		}

		if isSubagent {
			b.markSubagentDelta(p.ThreadID, false)
		} else {
			sess.mu.Lock()
			if sess.activeTurn != nil {
				sess.activeTurn.sawMsgDelta = false
			}
			sess.mu.Unlock()
		}

		b.emitACPUpdate(p.ThreadID, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    callID,
			"title":         bt.Spec.Name,
			"kind":          bt.ACPKind,
			"status":        "in_progress",
			"rawInput":      json.RawMessage(argsStr),
			"_meta": map[string]any{
				"toolName": bt.Spec.Name,
			},
		})

		outText, isErr, locs := b.invokeMCPTool(ctx, sess.threadID, callID, bt, argsStr)
		st := "completed"
		if isErr {
			st = "failed"
		}
		rawOutJSON, _ := json.Marshal(outText)
		upd := map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    callID,
			"status":        st,
			"rawOutput":     json.RawMessage(rawOutJSON),
			"content": []acp.ToolCallContent{
				{Type: "content", Content: &acp.ContentBlock{Type: "text", Text: outText}},
			},
			"_meta": map[string]any{
				"toolName": bt.Spec.Name,
			},
		}
		if len(locs) > 0 {
			upd["locations"] = locs
		}
		b.emitACPUpdate(p.ThreadID, upd)

		return map[string]any{
			"contentItems": []map[string]any{{"type": "inputText", "text": outText}},
			"success":      !isErr,
		}, nil
	})

	// 2. Command & File Change Approvals -> honor session permission mode or forward to ACP `session/request_permission`
	b.codexPeer.Handle("item/commandExecution/requestApproval", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ThreadID string `json:"threadId"`
			ItemID   string `json:"itemId"`
			Command  string `json:"command"`
			Cwd      string `json:"cwd"`
		}
		_ = json.Unmarshal(raw, &p)
		if sess := b.sessionForThread(p.ThreadID); sess != nil {
			sess.mu.Lock()
			modeID := sess.modeID
			sess.mu.Unlock()
			if isCodexBypassMode(modeID) {
				return map[string]any{"decision": "acceptForSession"}, nil
			}
		}
		var input json.RawMessage
		if strings.TrimSpace(p.Command) != "" {
			input, _ = json.Marshal(map[string]any{"command": p.Command, "cwd": p.Cwd})
		}
		decision := b.askACPPermission(ctx, p.ThreadID, p.ItemID, "execute", adapterkit.FirstNonEmpty(p.Command, "Execute command"), "exec_command", input, nil)
		return map[string]any{"decision": decision}, nil
	})

	b.codexPeer.Handle("item/fileChange/requestApproval", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ThreadID  string `json:"threadId"`
			ItemID    string `json:"itemId"`
			GrantRoot string `json:"grantRoot"`
		}
		_ = json.Unmarshal(raw, &p)
		if sess := b.sessionForThread(p.ThreadID); sess != nil {
			sess.mu.Lock()
			modeID := sess.modeID
			sess.mu.Unlock()
			if isCodexBypassMode(modeID) || isCodexAutoEditMode(modeID) {
				return map[string]any{"decision": "acceptForSession"}, nil
			}
		}
		var locs []acp.ToolCallLocation
		if p.GrantRoot != "" {
			locs = append(locs, acp.ToolCallLocation{Path: p.GrantRoot})
		}
		decision := b.askACPPermission(ctx, p.ThreadID, p.ItemID, "edit", "Apply file changes", "", nil, locs)
		return map[string]any{"decision": decision}, nil
	})

	// 3. Streaming Deltas
	b.codexPeer.OnNotify("item/agentMessage/delta", func(_ context.Context, raw json.RawMessage) {
		var p struct {
			ThreadID string `json:"threadId"`
			Delta    string `json:"delta"`
		}
		if json.Unmarshal(raw, &p) == nil && p.Delta != "" {
			if sess := b.lookupSession(p.ThreadID); sess != nil {
				sess.mu.Lock()
				if sess.activeTurn != nil {
					sess.activeTurn.sawMsgDelta = true
					sess.activeTurn.lastErrMsg = ""
				}
				sess.mu.Unlock()
			} else {
				b.markSubagentDelta(p.ThreadID, true)
			}
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       acp.TextBlock(p.Delta),
			})
		}
	})

	for _, rMethod := range []string{"item/reasoning/summaryTextDelta", "item/reasoning/textDelta"} {
		b.codexPeer.OnNotify(rMethod, func(_ context.Context, raw json.RawMessage) {
			var p struct {
				ThreadID string `json:"threadId"`
				Delta    string `json:"delta"`
			}
			if json.Unmarshal(raw, &p) == nil && p.Delta != "" {
				b.emitACPUpdate(p.ThreadID, map[string]any{
					"sessionUpdate": "agent_thought_chunk",
					"content":       acp.TextBlock(p.Delta),
				})
			}
		})
	}

	b.codexPeer.OnNotify("item/commandExecution/outputDelta", func(_ context.Context, raw json.RawMessage) {
		var p struct {
			ThreadID string `json:"threadId"`
			ItemID   string `json:"itemId"`
			Delta    string `json:"delta"`
		}
		if json.Unmarshal(raw, &p) == nil && p.Delta != "" && p.ItemID != "" {
			var snap string
			if sess := b.lookupSession(p.ThreadID); sess != nil {
				sess.mu.Lock()
				sess.commandLog().output(p.ItemID, p.Delta)
				if sess.activeTurn != nil {
					buf := sess.activeTurn.cmdOutputs[p.ItemID]
					if buf == nil {
						buf = &strings.Builder{}
						sess.activeTurn.cmdOutputs[p.ItemID] = buf
					}
					buf.WriteString(p.Delta)
					snap = buf.String()
				}
				sess.mu.Unlock()
			}
			if snap != "" {
				rawOut, _ := json.Marshal(snap)
				b.emitACPUpdate(p.ThreadID, map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    p.ItemID,
					"status":        "in_progress",
					"rawOutput":     json.RawMessage(rawOut),
					"content":       []acp.ToolCallContent{{Type: "content", Content: &acp.ContentBlock{Type: "text", Text: snap}}},
					"_meta":         map[string]any{"toolName": "exec_command"},
				})
			}
		}
	})

	b.codexPeer.OnNotify("skills/changed", b.onSkillsChanged)
	b.codexPeer.OnNotify("item/plan/delta", b.onPlanDelta)

	b.codexPeer.OnNotify("turn/plan/updated", func(_ context.Context, raw json.RawMessage) {
		var p struct {
			ThreadID string `json:"threadId"`
			Plan     []struct {
				Step   string `json:"step"`
				Status string `json:"status"`
			} `json:"plan"`
		}
		if json.Unmarshal(raw, &p) == nil && len(p.Plan) > 0 {
			entries := make([]acp.PlanEntry, 0, len(p.Plan))
			for _, pl := range p.Plan {
				st := "pending"
				switch pl.Status {
				case "inProgress":
					st = "in_progress"
				case "completed":
					st = "completed"
				}
				entries = append(entries, acp.PlanEntry{
					Content: pl.Step,
					Status:  st,
				})
			}
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "plan",
				"entries":       entries,
			})
		}
	})

	b.registerCodexItemNotifications()
	b.registerCodexTurnAndThreadNotifications()
}

func (b *Bridge) askACPPermission(ctx context.Context, sessionID, toolCallID, kind, title, toolName string, rawInput json.RawMessage, locs []acp.ToolCallLocation) string {
	var meta map[string]any
	if toolName != "" {
		meta = map[string]any{"toolName": toolName}
	}
	if sess := b.lookupSession(sessionID); sess != nil && toolCallID != "" {
		sess.mu.Lock()
		if sess.waitingPermission == nil {
			sess.waitingPermission = map[string]bool{}
		}
		sess.waitingPermission[toolCallID] = true
		sess.mu.Unlock()
		defer func() {
			sess.mu.Lock()
			delete(sess.waitingPermission, toolCallID)
			sess.mu.Unlock()
		}()
	}
	var res acp.RequestPermissionResult
	err := b.acpPeer.Call(ctx, acp.MethodSessionRequestPermission, acp.RequestPermissionParams{
		SessionID: b.acpSessionFor(sessionID),
		ToolCall: acp.PermissionToolCall{
			ToolCallID: adapterkit.FirstNonEmpty(toolCallID, "codex-perm"),
			Title:      title,
			Kind:       kind,
			RawInput:   rawInput,
			Locations:  locs,
			Meta:       meta,
		},
		Options: []acp.PermissionOption{
			{OptionID: "allow_once", Label: "Allow once", Kind: "allow_once"},
			{OptionID: "allow_always", Label: "Allow for session", Kind: "allow_always"},
			{OptionID: "reject_once", Label: "Reject", Kind: "reject_once"},
		},
	}, &res)
	if err != nil || res.Outcome.Outcome != "selected" {
		return "cancel"
	}
	switch res.Outcome.OptionID {
	case "allow_always":
		return "acceptForSession"
	case "allow_once":
		return "accept"
	default:
		return "decline"
	}
}
