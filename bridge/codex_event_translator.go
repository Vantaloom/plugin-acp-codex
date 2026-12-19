package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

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

		// Reset `sawMsgDelta` when entering a tool execution step so any post-tool non-delta final reply is never suppressed.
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
		// The command and its folder ride along as the call's input: the host recognises the command from them (the title
		// alone is a bare command line), for the approval card and for auto mode's review (L75).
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

	// 3. Streaming Deltas & Turn Lifecycle Notifications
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
				sess.commandLog().output(p.ItemID, p.Delta) // also after the turn: a background terminal's output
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

	b.codexPeer.OnNotify("item/started", func(_ context.Context, raw json.RawMessage) {
		var p struct {
			ThreadID string         `json:"threadId"`
			Item     map[string]any `json:"item"`
		}
		if json.Unmarshal(raw, &p) != nil || p.Item == nil {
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
		case "contextCompaction":
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "context_compaction",
				"toolCallId":    itemID,
				"title":         "正在压缩上下文…",
				"status":        "in_progress",
				"_meta":         map[string]any{"trigger": "codex"},
			})
		default:
			b.onNativeItemStarted(p.ThreadID, itemType, itemID, p.Item) // sleep, imageGeneration, /review (native_items.go)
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
		itemType, _ := p.Item["type"].(string)
		itemID, _ := p.Item["id"].(string)
		if codexToolItemTypes[itemType] {
			go b.steerInboxAfterItem(p.ThreadID)
		}

		switch itemType {
		case "plan":
			// Plan mode: the proposed plan is its own item, not part of the streamed message (plan_turn.go).
			b.onPlanCompleted(p.ThreadID, p.Item)

		case "agentMessage":
			alreadyStreamed := false
			if sess := b.lookupSession(p.ThreadID); sess != nil {
				sess.mu.Lock()
				if sess.activeTurn != nil {
					alreadyStreamed = sess.activeTurn.sawMsgDelta
					// Reset `sawMsgDelta` per completed `agentMessage` item so subsequent post-tool
					// non-delta `agentMessage` items in the same turn are NEVER suppressed!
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
			// An async message's questions (request_user_input_async) come after its text.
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
			st, _ := p.Item["status"].(string)
			acpSt := "completed"
			if st == "failed" {
				acpSt = "failed"
			}
			resBytes, _ := json.Marshal(p.Item["result"])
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
			rawOut, _ := json.Marshal(p.Item["agentsStates"])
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
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "context_compaction",
				"toolCallId":    itemID,
				"title":         "上下文已压缩",
				"status":        "completed",
				"_meta":         map[string]any{"trigger": "codex"},
			})
		default:
			b.onNativeItemCompleted(p.ThreadID, itemType, itemID, p.Item) // native_items.go
		}
	})

	b.codexPeer.OnNotify("item/commandExecution/terminalInteraction", b.onTerminalInteraction)
	b.codexPeer.OnNotify("thread/goal/updated", b.onGoalUpdated)
	b.codexPeer.OnNotify("thread/goal/cleared", b.onGoalCleared)

	b.codexPeer.OnNotify("error", func(_ context.Context, raw json.RawMessage) {
		var p struct {
			ThreadID  string `json:"threadId"`
			TurnID    string `json:"turnId"`
			WillRetry bool   `json:"willRetry"`
			Error     struct {
				Message           string          `json:"message"`
				AdditionalDetails string          `json:"additionalDetails"`
				CodexErrorInfo    json.RawMessage `json:"codexErrorInfo"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &p) != nil || p.ThreadID == "" {
			return
		}
		sess := b.lookupSession(p.ThreadID)
		if sess == nil {
			return
		}
		httpStatus := extractCodexErrorHTTPStatus(p.Error.CodexErrorInfo)
		fullMsg := strings.TrimSpace(p.Error.Message)
		if extra := strings.TrimSpace(p.Error.AdditionalDetails); extra != "" && !strings.Contains(fullMsg, extra) {
			if fullMsg == "" {
				fullMsg = extra
			} else {
				fullMsg = fullMsg + ": " + extra
			}
		}
		if httpStatus >= 400 && httpStatus != 424 && !strings.Contains(fullMsg, strconv.Itoa(httpStatus)) {
			if fullMsg == "" {
				fullMsg = fmt.Sprintf("HTTP %d", httpStatus)
			} else {
				fullMsg = fmt.Sprintf("HTTP %d: %s", httpStatus, fullMsg)
			}
		}

		sess.mu.Lock()
		tw := sess.activeTurn
		attempt := 0
		if tw != nil {
			if fullMsg != "" {
				tw.lastErrMsg = fullMsg
			}
			if p.WillRetry {
				tw.retryAttempt++
				attempt = tw.retryAttempt
			}
		}
		sess.mu.Unlock()

		if p.WillRetry && attempt > 0 {
			b.emitACPUpdate(p.ThreadID, map[string]any{
				"sessionUpdate": "api_retry",
				"content":       acp.TextBlock(adapterkit.FirstNonEmpty(fullMsg, "Retrying upstream request")),
				"_meta": map[string]any{
					"attempt":    attempt,
					"maxRetries": 2,
					"httpStatus": httpStatus,
				},
			})
		}
	})

	b.codexPeer.OnNotify("thread/tokenUsage/updated", func(_ context.Context, raw json.RawMessage) {
		var p struct {
			ThreadID   string `json:"threadId"`
			TokenUsage struct {
				ModelContextWindow *uint64 `json:"modelContextWindow"`
				Last               struct {
					TotalTokens           uint64 `json:"totalTokens"`
					InputTokens           uint64 `json:"inputTokens"`
					CachedInputTokens     uint64 `json:"cachedInputTokens"`
					CacheWriteInputTokens uint64 `json:"cacheWriteInputTokens"`
					OutputTokens          uint64 `json:"outputTokens"`
				} `json:"last"`
			} `json:"tokenUsage"`
		}
		if json.Unmarshal(raw, &p) != nil || p.ThreadID == "" {
			return
		}
		used := p.TokenUsage.Last.TotalTokens
		if used == 0 {
			used = p.TokenUsage.Last.InputTokens + p.TokenUsage.Last.OutputTokens
		}
		var win uint64
		if p.TokenUsage.ModelContextWindow != nil && *p.TokenUsage.ModelContextWindow > 0 {
			win = *p.TokenUsage.ModelContextWindow
		}
		if sess := b.lookupSession(p.ThreadID); sess != nil {
			sess.mu.Lock()
			if used > 0 {
				sess.lastContextUsed = used
			}
			if win > 0 {
				sess.lastContextWindow = win
			} else {
				win = sess.lastContextWindow
			}
			sess.mu.Unlock()
		}
		if used > 0 {
			upd := map[string]any{
				"sessionUpdate": "usage_update",
				"used":          used,
			}
			if win > 0 {
				upd["size"] = win
			}
			b.emitACPUpdate(p.ThreadID, upd)
		}
	})

	b.codexPeer.OnNotify("thread/compacted", func(_ context.Context, raw json.RawMessage) {
		var p struct {
			ThreadID string `json:"threadId"`
		}
		if json.Unmarshal(raw, &p) != nil || p.ThreadID == "" {
			return
		}
		b.emitACPUpdate(p.ThreadID, map[string]any{
			"sessionUpdate": "context_compaction",
			"title":         "上下文已压缩",
			"status":        "completed",
			"_meta":         map[string]any{"trigger": "codex"},
		})
	})

	b.codexPeer.OnNotify("account/rateLimits/updated", func(_ context.Context, raw json.RawMessage) {
		if qRes, err := ParseCodexRateLimitsResponse(raw); err == nil && len(qRes.Windows) > 0 {
			b.mu.RLock()
			var targetSID string
			for sid := range b.sessions {
				targetSID = sid
				break
			}
			b.mu.RUnlock()
			if targetSID != "" {
				b.emitACPUpdate(targetSID, map[string]any{
					"sessionUpdate":    "quota_update",
					"subscriptionType": qRes.SubscriptionType,
					"windows":          qRes.Windows,
				})
			}
		}
	})

	// A turn the bridge did not start itself (the compaction turn of thread/compact/start) is named only here; the
	// waiter needs its id to interrupt it (the stop button during a compaction). With no turn of the bridge's own running,
	// Codex started it (goal continuation): the host gets it as the agent's own turn (goal_turns.go).
	b.codexPeer.OnNotify("turn/started", func(_ context.Context, raw json.RawMessage) {
		var p struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if json.Unmarshal(raw, &p) != nil || p.Turn.ID == "" {
			return
		}
		if sess := b.lookupSession(p.ThreadID); sess != nil {
			if b.beginAgentTurn(sess, p.Turn.ID) {
				return
			}
			sess.mu.Lock()
			if tw := sess.activeTurn; tw != nil && tw.turnID == "" {
				tw.turnID = p.Turn.ID
			}
			sess.mu.Unlock()
		}
	})

	b.codexPeer.OnNotify("turn/completed", func(_ context.Context, raw json.RawMessage) {
		var p struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID     string `json:"id"`
				Status string `json:"status"`
				Error  *struct {
					Message           string          `json:"message"`
					AdditionalDetails string          `json:"additionalDetails"`
					CodexErrorInfo    json.RawMessage `json:"codexErrorInfo"`
				} `json:"error"`
			} `json:"turn"`
		}
		if json.Unmarshal(raw, &p) != nil {
			return
		}
		sess := b.lookupSession(p.ThreadID)
		if sess == nil {
			b.endSubagentTurn(p.ThreadID, p.Turn.Status)
			return
		}
		errMsg := ""
		if p.Turn.Error != nil {
			errMsg = strings.TrimSpace(p.Turn.Error.Message)
			if extra := strings.TrimSpace(p.Turn.Error.AdditionalDetails); extra != "" && !strings.Contains(errMsg, extra) {
				if errMsg == "" {
					errMsg = extra
				} else {
					errMsg = errMsg + ": " + extra
				}
			}
			if code := extractCodexErrorHTTPStatus(p.Turn.Error.CodexErrorInfo); code >= 400 && code != 424 && !strings.Contains(errMsg, strconv.Itoa(code)) {
				if errMsg == "" {
					errMsg = fmt.Sprintf("HTTP %d", code)
				} else {
					errMsg = fmt.Sprintf("HTTP %d: %s", code, errMsg)
				}
			}
		}
		sess.mu.Lock()
		tw := sess.activeTurn
		isFailed := strings.EqualFold(strings.TrimSpace(p.Turn.Status), "failed") || p.Turn.Error != nil
		if isFailed && tw != nil && tw.lastErrMsg != "" {
			if errMsg == "" || len(tw.lastErrMsg) > len(errMsg) {
				errMsg = tw.lastErrMsg
			}
		}
		sess.mu.Unlock()
		sameTurn := tw != nil && (p.Turn.ID == "" || tw.turnID == "" || tw.turnID == p.Turn.ID)
		if sameTurn && b.endAgentTurn(sess, tw, p.Turn.Status, errMsg) {
			return
		}
		if tw != nil {
			if sameTurn {
				// The turn is over now, not when its prompt handler gets round to it: a turn Codex starts right after
				// (goal continuation) must find no turn running (goal_turns.go).
				sess.mu.Lock()
				if p.Turn.ID != "" {
					sess.lastTurnID = p.Turn.ID
				} else if tw.turnID != "" {
					sess.lastTurnID = tw.turnID
				}
				if sess.activeTurn == tw {
					sess.activeTurn = nil
				}
				sess.mu.Unlock()
			}
			select {
			case tw.doneCh <- turnResult{status: p.Turn.Status, errMsg: errMsg}:
			default:
			}
		}
	})
}

func (b *Bridge) askACPPermission(ctx context.Context, sessionID, toolCallID, kind, title, toolName string, rawInput json.RawMessage, locs []acp.ToolCallLocation) string {
	var meta map[string]any
	if toolName != "" {
		meta = map[string]any{"toolName": toolName}
	}
	// While the host decides, a danger reflection may sample this call (fork_reflection.go).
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

// codexEffort is the effort Codex gets for a level the client picked ("" = none): a level Codex's own `model/list`
// gave a model goes as it is (L87: "none", "max" … are real levels of some models); anything else goes through
// normalizeCodexEffort as before.
func (b *Bridge) codexEffort(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" || v == "default" {
		return ""
	}
	b.catalogMu.Lock()
	reported := b.reportedEfforts[v]
	b.catalogMu.Unlock()
	if reported {
		return v
	}
	return normalizeCodexEffort(v)
}

// codexModelEfforts reads a `model/list` model's levels (app-server v2 Model.supportedReasoningEfforts, lowest first)
// and default (defaultReasoningEffort).
type codexModelEfforts struct {
	SupportedReasoningEfforts *[]struct {
		ReasoningEffort string `json:"reasoningEffort"`
	} `json:"supportedReasoningEfforts"`
	DefaultReasoningEffort string `json:"defaultReasoningEffort"`
}

// levels: ok = Codex sent the field (an empty list = the model has no levels; a Codex without it says nothing).
func (e codexModelEfforts) levels() (out []string, ok bool) {
	if e.SupportedReasoningEfforts == nil {
		return nil, false
	}
	for _, l := range *e.SupportedReasoningEfforts {
		if v := strings.TrimSpace(l.ReasoningEffort); v != "" {
			out = append(out, v)
		}
	}
	return out, true
}

func (b *Bridge) fetchCodexModelConfigOptions(parentCtx context.Context, currentModel string) []acp.SessionConfigOption {
	mCtx, cancel := context.WithTimeout(parentCtx, 4*time.Second)
	defer cancel()

	var allChoices []acp.SessionConfigChoice
	seen := make(map[string]struct{})
	selected := strings.TrimSpace(currentModel)
	cursor := ""
	reported := map[string]bool{}

	for page := 0; page < 5; page++ {
		params := map[string]any{"includeHidden": false}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var res struct {
			Data []struct {
				ID          string `json:"id"`
				Model       string `json:"model"`
				DisplayName string `json:"displayName"`
				Description string `json:"description"`
				Hidden      bool   `json:"hidden"`
				IsDefault   bool   `json:"isDefault"`
				codexModelEfforts
			} `json:"data"`
			NextCursor *string `json:"nextCursor"`
		}
		if err := b.codexPeer.Call(mCtx, "model/list", params, &res); err != nil {
			break
		}
		for _, item := range res.Data {
			if item.Hidden {
				continue
			}
			val := strings.TrimSpace(item.Model)
			if val == "" {
				val = strings.TrimSpace(item.ID)
			}
			if val == "" {
				continue
			}
			if _, dup := seen[val]; dup {
				continue
			}
			seen[val] = struct{}{}
			lbl := strings.TrimSpace(item.DisplayName)
			if lbl == "" {
				lbl = val
			}
			if selected == "" && item.IsDefault {
				selected = val
			}
			choice := acp.SessionConfigChoice{
				Value:       val,
				Name:        lbl,
				Label:       lbl,
				Description: strings.TrimSpace(item.Description),
			}
			if levels, ok := item.levels(); ok {
				for _, l := range levels {
					reported[strings.ToLower(l)] = true
				}
				// L87: the model's own levels and default, as Codex reports them.
				choice.Meta = acp.ModelEffortsMeta(levels, item.DefaultReasoningEffort)
			}
			allChoices = append(allChoices, choice)
		}
		if res.NextCursor == nil || strings.TrimSpace(*res.NextCursor) == "" {
			break
		}
		cursor = strings.TrimSpace(*res.NextCursor)
	}

	if len(allChoices) == 0 {
		return nil
	}
	b.catalogMu.Lock()
	b.reportedEfforts = reported
	b.catalogMu.Unlock()
	return []acp.SessionConfigOption{{
		ID:           "model",
		Name:         "Model",
		Category:     "model",
		Type:         "select",
		CurrentValue: selected,
		Options:      allChoices,
	}}
}

func extractCodexErrorHTTPStatus(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		switch strings.ToLower(strings.TrimSpace(asStr)) {
		case "unauthorized":
			return 401
		case "usagelimitexceeded":
			return 429
		case "internalservererror":
			return 500
		case "badrequest", "contextwindowexceeded":
			return 400
		}
		return 0
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return 0
	}
	var walk func(any) int
	walk = func(v any) int {
		switch x := v.(type) {
		case map[string]any:
			for k, child := range x {
				lk := strings.ToLower(k)
				if lk == "httpstatuscode" || lk == "http_status_code" || lk == "status" {
					if f, ok := child.(float64); ok && int(f) >= 400 && int(f) <= 599 {
						return int(f)
					}
				}
				if found := walk(child); found > 0 {
					return found
				}
			}
		}
		return 0
	}
	return walk(m)
}

// codexMCPToolName names a native Codex MCP call the way Claude Code names its MCP tools (mcp__<server>__<tool>), so
// the flow renders it like every other agent's MCP call ("调用 server · tool").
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
