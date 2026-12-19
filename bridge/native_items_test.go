package bridge

import (
	"testing"
)

func newNativeItemsWire(t *testing.T) *fakeCodexWire {
	t.Helper()
	w := newFakeCodexWire(t)
	w.b.mu.Lock()
	w.b.sessions["th-1"] = &bridgedSession{threadID: "th-1", activeTurn: &turnWaiter{turnID: "t-1", doneCh: make(chan turnResult, 1)}}
	w.b.mu.Unlock()
	return w
}

func TestSleepItemIsAWaitCall(t *testing.T) {
	w := newNativeItemsWire(t)
	w.codexSends(t, "item/started", map[string]any{"threadId": "th-1", "item": map[string]any{"type": "sleep", "id": "s-1", "durationMs": 43200000}})
	u := w.nextUpdate(t)
	in, _ := u["rawInput"].(map[string]any)
	if u["sessionUpdate"] != "tool_call" || metaTool(u) != "sleep" || in["duration_ms"] != float64(43200000) || u["status"] != "in_progress" {
		t.Fatalf("sleep started: %v", u)
	}
	w.codexSends(t, "item/completed", map[string]any{"threadId": "th-1", "item": map[string]any{"type": "sleep", "id": "s-1", "durationMs": 43200000}})
	if u := w.nextUpdate(t); u["toolCallId"] != "s-1" || u["status"] != "completed" {
		t.Fatalf("sleep completed: %v", u)
	}
}

func TestImageGenerationIsAReadOfTheSavedImage(t *testing.T) {
	w := newNativeItemsWire(t)
	w.codexSends(t, "item/started", map[string]any{"threadId": "th-1", "item": map[string]any{"type": "imageGeneration", "id": "ig-1", "status": "generating"}})
	if u := w.nextUpdate(t); metaTool(u) != "imagegen" || u["sessionUpdate"] != "tool_call" {
		t.Fatalf("imagegen started: %v", u)
	}
	w.codexSends(t, "item/completed", map[string]any{"threadId": "th-1", "item": map[string]any{
		"type": "imageGeneration", "id": "ig-1", "status": "completed", "revisedPrompt": "a red fox", "savedPath": "D:/w/fox.png",
	}})
	u := w.nextUpdate(t)
	in, _ := u["rawInput"].(map[string]any)
	if u["status"] != "completed" || in["path"] != "D:/w/fox.png" || in["prompt"] != "a red fox" {
		t.Fatalf("imagegen completed: %v", u)
	}
	w.codexSends(t, "item/completed", map[string]any{"threadId": "th-1", "item": map[string]any{
		"type": "imageGeneration", "id": "ig-2", "status": "failed", "failure": map[string]any{"message": "policy"},
	}})
	if u := w.nextUpdate(t); u["status"] != "failed" || u["rawOutput"] != "policy" {
		t.Fatalf("imagegen failed: %v", u)
	}
}

func TestReviewModeIsOneRow(t *testing.T) {
	w := newNativeItemsWire(t)
	w.codexSends(t, "item/started", map[string]any{"threadId": "th-1", "item": map[string]any{"type": "enteredReviewMode", "id": "r-1", "review": "current changes"}})
	opened := w.nextUpdate(t)
	if opened["sessionUpdate"] != "tool_call" || metaTool(opened) != "review" {
		t.Fatalf("review opened: %v", opened)
	}
	w.codexSends(t, "item/completed", map[string]any{"threadId": "th-1", "item": map[string]any{"type": "enteredReviewMode", "id": "r-1", "review": "current changes"}})
	w.codexSends(t, "item/completed", map[string]any{"threadId": "th-1", "item": map[string]any{"type": "exitedReviewMode", "id": "r-2", "review": "No issues found."}})
	done := w.nextUpdate(t)
	if done["toolCallId"] != "r-1" || done["status"] != "completed" || done["rawOutput"] != "No issues found." {
		t.Fatalf("review closed in the row it opened (once): %v", done)
	}
}

func TestAsyncQuestionsArePlanQuestions(t *testing.T) {
	w := newNativeItemsWire(t)
	w.codexSends(t, "item/completed", map[string]any{"threadId": "th-1", "item": map[string]any{
		"type": "agentMessage", "id": "m-1", "text": "两条路，你选：", "delivery": "async",
		"questions": []any{map[string]any{"title": "用哪个数据库？", "options": []any{"SQLite", "Postgres"}}},
	}})
	if u := w.nextUpdate(t); u["sessionUpdate"] != "agent_message_chunk" {
		t.Fatalf("text first: %v", u)
	}
	u := w.nextUpdate(t)
	in, _ := u["rawInput"].(map[string]any)
	qs, _ := in["questions"].([]any)
	q0, _ := qs[0].(map[string]any)
	if metaTool(u) != "request_user_input_async" || u["status"] != "completed" || q0["question"] != "用哪个数据库？" || len(q0["options"].([]any)) != 2 {
		t.Fatalf("questions: %v", u)
	}
}

func TestTerminalInteractionIsWriteStdin(t *testing.T) {
	w := newNativeItemsWire(t)
	w.codexSends(t, "item/started", map[string]any{"threadId": "th-1", "item": map[string]any{"type": "commandExecution", "id": "c-1", "command": "npm init", "processId": "p-7"}})
	_ = w.nextUpdate(t)
	w.codexSends(t, "item/commandExecution/terminalInteraction", map[string]any{"threadId": "th-1", "turnId": "t-1", "itemId": "c-1", "processId": "p-7", "stdin": "y\n"})
	u := w.nextUpdate(t)
	in, _ := u["rawInput"].(map[string]any)
	if metaTool(u) != "write_stdin" || u["sessionUpdate"] != "tool_call" || in["shell_id"] != "p-7" || in["input"] != "y\n" || in["command"] != "npm init" {
		t.Fatalf("write_stdin: %v", u)
	}
}
