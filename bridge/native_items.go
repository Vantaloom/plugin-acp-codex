package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// Thread items and notifications Codex reports that the bridge did not translate before L81 — the flow showed nothing
// for them. Each becomes a tool call the adapter's rules put on an existing row (tool_assimilation.go):
//
//	sleep                                     → "sleep"                    (wait row, titled by its duration)
//	imageGeneration                           → "imagegen"                 (read row 生成, the saved image)
//	enteredReviewMode … exitedReviewMode      → "review"                   (verb row 审查, the review in it)
//	agentMessage with questions (async input) → "request_user_input_async" (plan question row; the answer is the
//	                                                                         user's next message, so no form)
//	item/commandExecution/terminalInteraction → "write_stdin"              (process input row)

// onNativeItemStarted handles item/started of the item types above; reports whether it did.
func (b *Bridge) onNativeItemStarted(threadID, itemType, itemID string, item map[string]any) bool {
	switch itemType {
	case "sleep":
		ms, _ := item["durationMs"].(float64)
		rawIn, _ := json.Marshal(map[string]any{"duration_ms": int64(ms)})
		b.emitACPUpdate(threadID, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    itemID,
			"title":         "sleep",
			"kind":          "other",
			"status":        "in_progress",
			"rawInput":      json.RawMessage(rawIn),
			"_meta":         map[string]any{"toolName": "sleep"},
		})
	case "imageGeneration":
		prompt, _ := item["revisedPrompt"].(string)
		rawIn, _ := json.Marshal(map[string]any{"prompt": prompt})
		b.emitACPUpdate(threadID, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    itemID,
			"title":         "imagegen",
			"kind":          "read",
			"status":        "in_progress",
			"rawInput":      json.RawMessage(rawIn),
			"_meta":         map[string]any{"toolName": "imagegen"},
		})
	case "enteredReviewMode":
		b.startReview(threadID, itemID, item)
	default:
		return false
	}
	return true
}

// onNativeItemCompleted handles item/completed of the item types above; reports whether it did.
func (b *Bridge) onNativeItemCompleted(threadID, itemType, itemID string, item map[string]any) bool {
	switch itemType {
	case "sleep":
		b.emitACPUpdate(threadID, map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    itemID,
			"status":        "completed",
			"_meta":         map[string]any{"toolName": "sleep"},
		})
	case "imageGeneration":
		b.completeImageGeneration(threadID, itemID, item)
	case "enteredReviewMode":
		b.startReview(threadID, itemID, item)
	case "exitedReviewMode":
		b.finishReview(threadID, itemID, item)
	default:
		return false
	}
	return true
}

func (b *Bridge) completeImageGeneration(threadID, itemID string, item map[string]any) {
	prompt, _ := item["revisedPrompt"].(string)
	saved, _ := item["savedPath"].(string)
	status, _ := item["status"].(string)
	in := map[string]any{"prompt": prompt}
	if strings.TrimSpace(saved) != "" {
		in["path"] = saved
	}
	rawIn, _ := json.Marshal(in)
	upd := map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    itemID,
		"status":        "completed",
		"rawInput":      json.RawMessage(rawIn),
		"_meta":         map[string]any{"toolName": "imagegen"},
	}
	if failure, ok := item["failure"].(map[string]any); ok || strings.EqualFold(status, "failed") {
		upd["status"] = "failed"
		msg, _ := failure["message"].(string)
		if msg == "" {
			raw, _ := json.Marshal(failure)
			msg = string(raw)
		}
		rawOut, _ := json.Marshal(msg)
		upd["rawOutput"] = json.RawMessage(rawOut)
	}
	b.emitACPUpdate(threadID, upd)
}

// startReview opens the /review row once (item/started and item/completed both carry enteredReviewMode).
func (b *Bridge) startReview(threadID, itemID string, item map[string]any) {
	sess := b.lookupSession(threadID)
	if sess == nil {
		return
	}
	sess.mu.Lock()
	already := sess.reviewCallID == itemID
	sess.reviewCallID = itemID
	sess.mu.Unlock()
	if already {
		return
	}
	hint, _ := item["review"].(string)
	rawIn, _ := json.Marshal(map[string]any{"description": hint})
	b.emitACPUpdate(threadID, map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    itemID,
		"title":         "review",
		"kind":          "other",
		"status":        "in_progress",
		"rawInput":      json.RawMessage(rawIn),
		"_meta":         map[string]any{"toolName": "review"},
	})
}

// finishReview puts the review into the row /review opened (its own row when none was).
func (b *Bridge) finishReview(threadID, itemID string, item map[string]any) {
	callID := itemID
	if sess := b.lookupSession(threadID); sess != nil {
		sess.mu.Lock()
		if sess.reviewCallID != "" {
			callID = sess.reviewCallID
			sess.reviewCallID = ""
		}
		sess.mu.Unlock()
	}
	review, _ := item["review"].(string)
	rawOut, _ := json.Marshal(review)
	b.emitACPUpdate(threadID, map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    callID,
		"status":        "completed",
		"rawOutput":     json.RawMessage(rawOut),
		"content":       []acp.ToolCallContent{{Type: "content", Content: &acp.ContentBlock{Type: "text", Text: review}}},
		"_meta":         map[string]any{"toolName": "review"},
	})
}

// emitAsyncQuestions shows the questions of an async agent message (request_user_input_async) after its text.
func (b *Bridge) emitAsyncQuestions(threadID, itemID string, item map[string]any) {
	qs, _ := item["questions"].([]any)
	if len(qs) == 0 {
		return
	}
	var questions []map[string]any
	for _, q := range qs {
		qm, _ := q.(map[string]any)
		title, _ := qm["title"].(string)
		if strings.TrimSpace(title) == "" {
			continue
		}
		entry := map[string]any{"question": title}
		if opts, ok := qm["options"].([]any); ok && len(opts) > 0 {
			entry["options"] = opts
		}
		questions = append(questions, entry)
	}
	if len(questions) == 0 {
		return
	}
	rawIn, _ := json.Marshal(map[string]any{"questions": questions})
	b.emitACPUpdate(threadID, map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    itemID + "-questions",
		"title":         "request_user_input_async",
		"kind":          "think",
		"status":        "completed",
		"rawInput":      json.RawMessage(rawIn),
		"_meta":         map[string]any{"toolName": "request_user_input_async"},
	})
}

// onTerminalInteraction: write_stdin typed into a running command (item/commandExecution/terminalInteraction). Its
// output keeps arriving on the command's own row; this row says what was typed.
func (b *Bridge) onTerminalInteraction(_ context.Context, raw json.RawMessage) {
	var p struct {
		ThreadID  string `json:"threadId"`
		ItemID    string `json:"itemId"`
		ProcessID string `json:"processId"`
		Stdin     string `json:"stdin"`
	}
	if json.Unmarshal(raw, &p) != nil || p.ThreadID == "" || p.ItemID == "" {
		return
	}
	command := ""
	seq := 0
	if sess := b.lookupSession(p.ThreadID); sess != nil {
		sess.mu.Lock()
		if c := sess.commandLog().byItem[p.ItemID]; c != nil {
			command = c.command
		}
		sess.stdinSeq++
		seq = sess.stdinSeq
		sess.mu.Unlock()
	}
	rawIn, _ := json.Marshal(map[string]any{"shell_id": p.ProcessID, "input": p.Stdin, "command": command})
	b.emitACPUpdate(p.ThreadID, map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    fmt.Sprintf("%s-stdin-%d", p.ItemID, seq),
		"title":         "write_stdin",
		"kind":          "execute",
		"status":        "completed",
		"rawInput":      json.RawMessage(rawIn),
		"_meta":         map[string]any{"toolName": "write_stdin"},
	})
}
