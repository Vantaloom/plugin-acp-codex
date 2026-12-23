package bridge

import (
	"context"
	"encoding/json"
	"strings"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

func (b *Bridge) registerCodexItemNotifications() {
	b.codexPeer.OnNotify("item/started", func(_ context.Context, raw json.RawMessage) {
		var p struct {
			ThreadID string         `json:"threadId"`
			Item     map[string]any `json:"item"`
		}
		if json.Unmarshal(raw, &p) != nil || p.Item == nil {
			return
		}
		if f := b.forkFor(p.ThreadID); f != nil {
			f.onItem(false, p.Item)
			return
		}
		itemType, _ := p.Item["type"].(string)
		itemID, _ := p.Item["id"].(string)
		if itemType == "agentMessage" {
			if sess := b.lookupSession(p.ThreadID); sess != nil {
				sess.mu.Lock()
				if sess.activeTurn != nil {
					sess.activeTurn.sawMsgDelta = false
				}
				sess.mu.Unlock()
			} else {
				b.markSubagentDelta(p.ThreadID, false)
			}
			return
		}
		if itemID == "" {
			return
		}
		switch itemType {
		case "commandExecution":
			cmd, _ := p.Item["command"].(string)
			if sess := b.lookupSession(p.ThreadID); sess != nil {
				procID, _ := p.Item["processId"].(string)
				sess.mu.Lock()
				sess.commandLog().started(itemID, procID, cmd)
				sess.mu.Unlock()
			}
			rawIn, _ := json.Marshal(map[string]any{"command": cmd, "cwd": p.Item["cwd"]})
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    itemID,
				"title":         adapterkit.FirstNonEmpty(cmd, "command"),
				"kind":          "execute",
				"status":        "in_progress",
				"rawInput":      json.RawMessage(rawIn),
				"_meta":         map[string]any{"toolName": "exec_command"},
			})
		case "fileChange":
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    itemID,
				"title":         "Apply patch",
				"kind":          "edit",
				"status":        "in_progress",
				"_meta":         map[string]any{"toolName": "apply_patch"},
			})
		case "mcpToolCall":
			tName, _ := p.Item["tool"].(string)
			server, _ := p.Item["server"].(string)
			rawIn, _ := json.Marshal(p.Item["arguments"])
			if bt, ok := b.mountedTool(p.ThreadID, p.Item); ok {
				b.openMountedRow(p.ThreadID, itemID, bt, argumentsOrEmpty(rawIn))
				return
			}
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    itemID,
				"title":         adapterkit.FirstNonEmpty(tName, "mcp_tool"),
				"kind":          classifyCodexMcpToolKind(tName),
				"status":        "in_progress",
				"rawInput":      json.RawMessage(rawIn),
				"_meta":         map[string]any{"toolName": codexMCPToolName(server, tName)},
			})
		case "webSearch":
			q, _ := p.Item["query"].(string)
			rawIn, _ := json.Marshal(map[string]any{"query": q})
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    itemID,
				"title":         "Search: " + q,
				"kind":          "search",
				"status":        "in_progress",
				"rawInput":      json.RawMessage(rawIn),
				"_meta":         map[string]any{"toolName": "web_search"},
			})
		case "imageView":
			imgPath, _ := p.Item["path"].(string)
			rawIn, _ := json.Marshal(map[string]any{"path": imgPath})
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    itemID,
				"title":         adapterkit.FirstNonEmpty(imgPath, "view_image"),
				"kind":          "read",
				"status":        "in_progress",
				"rawInput":      json.RawMessage(rawIn),
				"_meta":         map[string]any{"toolName": "view_image"},
			})
		case "collabAgentToolCall":
			collabTool, _ := p.Item["tool"].(string)
			tName := codexCollabToolName(collabTool)
			rawIn, _ := json.Marshal(p.Item)
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    itemID,
				"title":         b.collabCallTitle(collabTool, p.Item),
				"kind":          "think",
				"status":        "in_progress",
				"rawInput":      json.RawMessage(rawIn),
				"_meta":         map[string]any{"toolName": tName},
			})
		case "subAgentActivity":
			b.onSubagentActivity(p.ThreadID, itemID, p.Item)
		case "contextCompaction":
			b.onCompactionStarted(p.ThreadID, itemID)
		default:
			b.onNativeItemStarted(p.ThreadID, itemType, itemID, p.Item)
		}
	})

	b.codexPeer.OnNotify("item/completed", func(_ context.Context, raw json.RawMessage) {
		var p struct {
			ThreadID string         `json:"threadId"`
			Item     map[string]any `json:"item"`
		}
		if json.Unmarshal(raw, &p) != nil || p.Item == nil {
			return
		}
		if f := b.forkFor(p.ThreadID); f != nil {
			f.onItem(true, p.Item)
			return
		}
		itemType, _ := p.Item["type"].(string)
		itemID, _ := p.Item["id"].(string)
		if codexToolItemTypes[itemType] {
			go b.steerInboxAfterItem(p.ThreadID)
		}

		switch itemType {
		case "plan":
			b.onPlanCompleted(p.ThreadID, p.Item)

		case "agentMessage":
			alreadyStreamed := false
			if sess := b.lookupSession(p.ThreadID); sess != nil {
				sess.mu.Lock()
				if sess.activeTurn != nil {
					alreadyStreamed = sess.activeTurn.sawMsgDelta
					sess.activeTurn.sawMsgDelta = false
				}
				sess.mu.Unlock()
			} else if saw, ok := b.takeSubagentDelta(p.ThreadID); ok {
				alreadyStreamed = saw
			}
			txt, _ := p.Item["text"].(string)
			if txt != "" && !alreadyStreamed {
				b.emitACPUpdate(p.ThreadID, map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       acp.TextBlock(txt),
				})
			}
			b.emitAsyncQuestions(p.ThreadID, itemID, p.Item)

		case "commandExecution":
			if procID, _ := p.Item["processId"].(string); procID != "" {
				if sess := b.lookupSession(p.ThreadID); sess != nil {
					sess.mu.Lock()
					sess.commandLog().started(itemID, procID, "")
					sess.mu.Unlock()
				}
			}
			out, _ := p.Item["aggregatedOutput"].(string)
			if out == "" {
				if sess := b.lookupSession(p.ThreadID); sess != nil {
					sess.mu.Lock()
					if sess.activeTurn != nil && sess.activeTurn.cmdOutputs[itemID] != nil {
						out = sess.activeTurn.cmdOutputs[itemID].String()
					}
					sess.mu.Unlock()
				}
			}
			st, _ := p.Item["status"].(string)
			acpSt := "completed"
			if st == "failed" || st == "declined" {
				acpSt = "failed"
			}
			rawOut, _ := json.Marshal(out)
			cmdMeta := map[string]any{"toolName": "exec_command"}
			if ec, ok := p.Item["exitCode"].(float64); ok {
				cmdMeta["exitCode"] = int(ec)
			}
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    itemID,
				"status":        acpSt,
				"rawOutput":     json.RawMessage(rawOut),
				"content":       []acp.ToolCallContent{{Type: "content", Content: &acp.ContentBlock{Type: "text", Text: out}}},
				"_meta":         cmdMeta,
			})

		case "fileChange":
			st, _ := p.Item["status"].(string)
			acpSt := "completed"
			if st == "failed" || st == "declined" {
				acpSt = "failed"
			}
			var locs []acp.ToolCallLocation
			var diffTexts []string
			var diffContents []acp.ToolCallContent
			if changes, ok := p.Item["changes"].([]any); ok {
				for _, ch := range changes {
					if cm, okM := ch.(map[string]any); okM {
						pathStr, _ := cm["path"].(string)
						diffStr, _ := cm["diff"].(string)
						if pathStr != "" {
							locs = append(locs, acp.ToolCallLocation{Path: pathStr, Line: 1})
						}
						if diffStr != "" {
							diffTexts = append(diffTexts, diffStr)
							if pathStr != "" {
								diffContents = append(diffContents, acp.ToolCallContent{
									Type: "diff",
									Path: pathStr,
									Patch: &acp.DiffPatchSpec{
										Format: "git_patch",
										Text:   diffStr,
									},
								})
							}
						}
					}
				}
			}
			joinedDiff := strings.Join(diffTexts, "\n")
			if len(diffContents) == 0 {
				diffContents = []acp.ToolCallContent{{Type: "content", Content: &acp.ContentBlock{Type: "text", Text: joinedDiff}}}
			}
			rawOut, _ := json.Marshal(joinedDiff)
			upd := map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    itemID,
				"status":        acpSt,
				"rawOutput":     json.RawMessage(rawOut),
				"content":       diffContents,
				"_meta":         map[string]any{"toolName": "apply_patch"},
			}
			if len(locs) > 0 {
				upd["locations"] = locs
			}
			b.emitACPUpdate(p.ThreadID, upd)

		case "mcpToolCall", "webSearch":
			if bt, ok := b.mountedTool(p.ThreadID, p.Item); ok {
				b.closeMountedRow(p.ThreadID, itemID, bt, p.Item)
				return
			}
			st, _ := p.Item["status"].(string)
			acpSt := "completed"
			if st == "failed" {
				acpSt = "failed"
			}
			resBytes, _ := json.Marshal(mcpRowOutput(p.Item))
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    itemID,
				"status":        acpSt,
				"rawOutput":     json.RawMessage(resBytes),
			})

		case "imageView":
			imgPath, _ := p.Item["path"].(string)
			rawIn, _ := json.Marshal(map[string]any{"path": imgPath})
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    itemID,
				"status":        "completed",
				"rawInput":      json.RawMessage(rawIn),
				"_meta":         map[string]any{"toolName": "view_image"},
			})

		case "collabAgentToolCall":
			b.noteSpawnedAgents(p.ThreadID, itemID, p.Item)
			collabTool, _ := p.Item["tool"].(string)
			tName := codexCollabToolName(collabTool)
			st, _ := p.Item["status"].(string)
			acpSt := "completed"
			if st == "failed" {
				acpSt = "failed"
			}
			rawIn, _ := json.Marshal(p.Item)
			rawOut, _ := json.Marshal(b.subagentReports(p.Item))
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    itemID,
				"title":         b.collabCallTitle(collabTool, p.Item),
				"status":        acpSt,
				"rawInput":      json.RawMessage(rawIn),
				"rawOutput":     json.RawMessage(rawOut),
				"_meta":         map[string]any{"toolName": tName},
			})

		case "contextCompaction":
			b.onCompactionCompleted(p.ThreadID, itemID)
		default:
			b.onNativeItemCompleted(p.ThreadID, itemType, itemID, p.Item)
		}
	})

	b.codexPeer.OnNotify("item/commandExecution/terminalInteraction", b.onTerminalInteraction)
}

func codexMCPToolName(server, tool string) string {
	server, tool = strings.TrimSpace(server), strings.TrimSpace(tool)
	if server == "" || tool == "" {
		return tool
	}
	return "mcp__" + server + "__" + tool
}

func classifyCodexMcpToolKind(toolName string) string {
	lower := strings.ToLower(strings.TrimSpace(toolName))
	if idx := strings.LastIndex(lower, "__"); idx >= 0 && idx+2 < len(lower) {
		lower = lower[idx+2:]
	}
	switch lower {
	case "read", "read_file", "vantaloom_read_file":
		return "read"
	case "glob", "grep", "search", "vantaloom_glob", "vantaloom_grep":
		return "search"
	case "edit", "write", "edit_file", "write_file", "apply_patch", "vantaloom_edit_file", "vantaloom_write_file":
		return "edit"
	case "exec", "bash", "vantaloom_exec", "vantaloom_process_output", "vantaloom_process_input", "vantaloom_process_kill":
		return "execute"
	default:
		return "other"
	}
}
