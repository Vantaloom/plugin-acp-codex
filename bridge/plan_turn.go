package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// "/plan <task>" (acp.PlanTurnCommand) runs one turn in Codex's own Plan collaboration mode: `turn/start` carries
// `collaborationMode: {mode: "plan", ...}` (an experimental field; the bridge initializes with experimentalApi), Codex
// plans read-only, may ask through request_user_input, and proposes the plan as a `plan` item (streamed with
// item/plan/delta, kept apart from the message text), which is shown in its reply where it was written. A
// collaboration mode sticks to the thread, so the first normal turn after a plan turn sends mode "default". Turns that
// never had a plan turn send nothing (Codex keeps its own default).

// turnCollaborationMode returns the `collaborationMode` for this turn's `turn/start` (nil: leave Codex's as it is).
func (sess *bridgedSession) turnCollaborationMode(plan bool) (map[string]any, error) {
	sess.mu.Lock()
	wasPlan := sess.planTurn
	model := strings.TrimSpace(sess.modelID)
	if model == "" || model == "default" {
		model = strings.TrimSpace(sess.threadModel)
	}
	effort := sess.effort // already what Codex takes (Bridge.codexEffort)
	sess.mu.Unlock()
	if !plan && !wasPlan {
		return nil, nil
	}
	if model == "" {
		return nil, errors.New("codex reported no model for this thread, so the plan mode cannot be set")
	}
	mode := "default"
	if plan {
		mode = acp.TurnModePlan
	}
	var reasoning any
	if effort != "" {
		reasoning = effort
	}
	// developer_instructions null: Codex uses its built-in instructions for the mode.
	return map[string]any{
		"mode": mode,
		"settings": map[string]any{
			"model":                  model,
			"reasoning_effort":       reasoning,
			"developer_instructions": nil,
		},
	}, nil
}

// onPlanDelta shows the proposed plan as it streams, in its place among the message text.
func (b *Bridge) onPlanDelta(_ context.Context, raw json.RawMessage) {
	var p struct {
		ThreadID string `json:"threadId"`
		ItemID   string `json:"itemId"`
		Delta    string `json:"delta"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Delta == "" {
		return
	}
	first := false
	if sess := b.lookupSession(p.ThreadID); sess != nil {
		sess.mu.Lock()
		if tw := sess.activeTurn; tw != nil {
			if tw.planStreamed == nil {
				tw.planStreamed = map[string]bool{}
			}
			first = !tw.planStreamed[p.ItemID]
			tw.planStreamed[p.ItemID] = true
		}
		sess.mu.Unlock()
	}
	text := p.Delta
	if first {
		text = "\n\n" + strings.TrimLeft(text, "\r\n")
	}
	b.emitACPUpdate(p.ThreadID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": acp.TextBlock(text)})
}

// onPlanCompleted closes the plan off from what follows; a plan that did not stream is shown whole (the completed
// item is authoritative, but text already on screen is not sent twice).
func (b *Bridge) onPlanCompleted(threadID string, item map[string]any) {
	itemID, _ := item["id"].(string)
	streamed := false
	if sess := b.lookupSession(threadID); sess != nil {
		sess.mu.Lock()
		if tw := sess.activeTurn; tw != nil {
			streamed = tw.planStreamed[itemID]
		}
		sess.mu.Unlock()
	}
	text := "\n\n"
	if !streamed {
		plan, _ := item["text"].(string)
		if strings.TrimSpace(plan) == "" {
			return
		}
		text = "\n\n" + strings.TrimSpace(plan) + "\n\n"
	}
	b.emitACPUpdate(threadID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": acp.TextBlock(text)})
}
