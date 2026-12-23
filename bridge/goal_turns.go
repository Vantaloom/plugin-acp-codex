package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// Codex Goals and the turns Codex starts by itself (L81).
//
// A goal (create_goal / update_goal, or the runtime itself: budget or usage limits, three turns without progress) makes no
// thread item; app-server only sends thread/goal/updated {threadId, turnId, goal} and thread/goal/cleared. The bridge
// reports each as a goal snapshot (acp.GoalSnapshotUpdate): one tool call id per goal per turn, so the goal's row updates
// in place.
//
// While a goal is active and the thread goes idle, Codex starts the next turn itself (turn_trigger "goal": no
// userMessage, and turn/started does not say why). Before L81 the bridge only kept turns it had started, and the host
// dropped everything such a turn did. Now a turn/started with no turn of the bridge's own running is the agent's turn:
// the host is told (acp.MethodVantaloomAgentTurnStarted, trigger goal while the goal is active), keeps it as a turn, and
// interjections reach it through turn/steer like any turn; its turn/completed ends it (MethodVantaloomAgentTurnEnded).

// codexGoalWire is app-server's ThreadGoal (v2, camelCase).
type codexGoalWire struct {
	Objective       string `json:"objective"`
	Status          string `json:"status"`
	TokenBudget     *int64 `json:"tokenBudget"`
	TokensUsed      int64  `json:"tokensUsed"`
	TimeUsedSeconds int64  `json:"timeUsedSeconds"`
}

func (g codexGoalWire) snapshot() acp.GoalSnapshot {
	s := acp.GoalSnapshot{
		Objective:       strings.TrimSpace(g.Objective),
		Status:          acp.NormalizeGoalStatus(g.Status),
		TokensUsed:      g.TokensUsed,
		TimeUsedSeconds: g.TimeUsedSeconds,
	}
	if g.TokenBudget != nil {
		s.TokenBudget = *g.TokenBudget
	}
	return s
}

func (b *Bridge) onGoalUpdated(_ context.Context, raw json.RawMessage) {
	var p struct {
		ThreadID string        `json:"threadId"`
		TurnID   string        `json:"turnId"`
		Goal     codexGoalWire `json:"goal"`
	}
	if json.Unmarshal(raw, &p) != nil || p.ThreadID == "" {
		return
	}
	b.emitGoal(p.ThreadID, p.TurnID, p.Goal.snapshot())
}

func (b *Bridge) onGoalCleared(_ context.Context, raw json.RawMessage) {
	var p struct {
		ThreadID string `json:"threadId"`
	}
	if json.Unmarshal(raw, &p) != nil || p.ThreadID == "" {
		return
	}
	sess := b.lookupSession(p.ThreadID)
	if sess == nil {
		return
	}
	sess.mu.Lock()
	var last acp.GoalSnapshot
	if sess.goal != nil {
		last = *sess.goal
	}
	sess.mu.Unlock()
	last.Status = acp.GoalStatusCleared
	b.emitGoal(p.ThreadID, "", last)
}

// emitGoal reports a goal snapshot of the user's thread (a sub-agent thread's goal is not the conversation's).
func (b *Bridge) emitGoal(threadID, turnID string, snap acp.GoalSnapshot) {
	sess := b.lookupSession(threadID)
	if sess == nil {
		return
	}
	sess.mu.Lock()
	kept := snap
	sess.goal = &kept
	key := strings.TrimSpace(turnID)
	if key == "" && sess.activeTurn != nil {
		key = sess.activeTurn.turnID
	}
	first := key == "" || key != sess.goalTurnKey
	if first {
		sess.goalTurnKey = key
		sess.goalSeq++
	}
	callID := fmt.Sprintf("goal-%s-%d", threadID, sess.goalSeq)
	sess.mu.Unlock()
	b.emitACPUpdate(threadID, acp.GoalSnapshotUpdate(callID, snap, first))
}

// beginAgentTurn takes a turn/started of the user's thread when no turn of the bridge's own is running: Codex started it
// (goal continuation). Reports whether it did.
func (b *Bridge) beginAgentTurn(sess *bridgedSession, turnID string) bool {
	sess.mu.Lock()
	if sess.activeTurn != nil {
		sess.mu.Unlock()
		return false
	}
	tw := &turnWaiter{
		turnID:     turnID,
		external:   true,
		cmdOutputs: make(map[string]*strings.Builder),
		doneCh:     make(chan turnResult, 1),
	}
	sess.activeTurn = tw
	sess.turns = append(sess.turns, threadTurn{turnID: turnID, external: true})
	trigger, title := acp.AgentTurnTriggerAgent, ""
	if g := sess.goal; g != nil && g.Status == acp.GoalStatusActive {
		trigger, title = acp.AgentTurnTriggerGoal, g.Objective
	}
	sess.mu.Unlock()
	if err := b.acpPeer.Notify(acp.MethodVantaloomAgentTurnStarted, acp.AgentTurnStartedParams{
		SessionID: b.acpSessionFor(sess.threadID),
		TurnID:    turnID,
		Trigger:   trigger,
		Title:     title,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "[codex] reporting the turn Codex started failed: %v\n", err)
	}
	return true
}

// endAgentTurn reports the end of a turn Codex started. Reports whether tw was one.
func (b *Bridge) endAgentTurn(sess *bridgedSession, tw *turnWaiter, status, errMsg string) bool {
	if tw == nil || !tw.external {
		return false
	}
	sess.mu.Lock()
	if tw.turnID != "" {
		sess.lastTurnID = tw.turnID
	}
	if sess.activeTurn == tw {
		sess.activeTurn = nil
	}
	sess.mu.Unlock()
	stop := "end_turn"
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "interrupted":
		stop = "cancelled"
	case "failed":
		stop = "error"
		if errMsg == "" {
			errMsg = "Codex turn failed"
		}
	}
	if err := b.acpPeer.Notify(acp.MethodVantaloomAgentTurnEnded, acp.AgentTurnEndedParams{
		SessionID:  b.acpSessionFor(sess.threadID),
		TurnID:     tw.turnID,
		StopReason: stop,
		Error:      errMsg,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "[codex] reporting the end of the turn Codex started failed: %v\n", err)
	}
	return true
}
