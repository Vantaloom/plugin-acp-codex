package bridge

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// Rolling back a live Codex thread in place, so a retry or a rollback does not restart the process and replay the whole
// history. Codex 0.174 has `thread/revert {threadId, beforeTurnId}`: that turn and everything after it leave the
// thread's durable history, also across a compaction (the history from before it comes back). It needs a persistent
// thread started with historyMode "paginated"; the old `thread/rollback {numTurns}` no longer exists.
//
// The bridge therefore keeps the thread's turns in order, with the round each belongs to, from the moment a turn is asked
// for: a failed or stopped turn is in Codex's history as much as a finished one.

type threadTurn struct {
	roundID string
	turnID  string // "" while (or because) Codex has not started it
	// external: Codex started it itself (goal continuation). The host keeps it as a round of its own, under an id the
	// bridge does not know.
	external bool
}

// noteRoundTurn records a turn that is about to start for a round. setRoundTurn names it once Codex has.
func (s *bridgedSession) noteRoundTurn(roundID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turns = append(s.turns, threadTurn{roundID: strings.TrimSpace(roundID)})
}

// noteCompactTurn records a compaction turn. Without a round of its own it belongs to the one before it.
func (s *bridgedSession) noteCompactTurn(roundID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	roundID = strings.TrimSpace(roundID)
	if n := len(s.turns); roundID == "" && n > 0 {
		s.turns = append(s.turns, threadTurn{roundID: s.turns[n-1].roundID, external: s.turns[n-1].external})
		return
	}
	s.turns = append(s.turns, threadTurn{roundID: roundID})
}

// setRoundTurnLocked gives the turn last recorded its Codex id. s.mu is held.
func (s *bridgedSession) setRoundTurnLocked(turnID string) {
	if n := len(s.turns); n > 0 && s.turns[n-1].turnID == "" {
		s.turns[n-1].turnID = turnID
	}
}

// cutFor is the index in s.turns from which a rollback drops turns; -1 when the round is not in this thread (it was
// replayed into it, or the ids do not line up). s.mu is held.
func (s *bridgedSession) cutFor(p acp.SessionRollbackParams) int {
	if rid := strings.TrimSpace(p.RoundID); rid != "" {
		first := slices.IndexFunc(s.turns, func(t threadTurn) bool { return t.roundID == rid })
		if first >= 0 {
			if p.Inclusive {
				return first
			}
			end := first + 1
			for i := end; i < len(s.turns); i++ {
				if s.turns[i].roundID == rid {
					end = i + 1
				}
			}
			return end
		}
	}
	// A round Codex started itself: found through the rounds that stay. Behind the last one this thread knows come as
	// many turns of Codex's own as the host keeps rounds the thread does not know.
	for i := len(p.KeptRoundIDs) - 1; i >= 0; i-- {
		last := -1
		for j, t := range s.turns {
			if t.roundID != "" && t.roundID == p.KeptRoundIDs[i] {
				last = j
			}
		}
		if last < 0 {
			continue
		}
		cut := last + 1
		for range len(p.KeptRoundIDs) - 1 - i {
			if cut >= len(s.turns) || !s.turns[cut].external {
				return -1
			}
			cut++
		}
		if cut < len(s.turns) && s.turns[cut].external {
			return cut
		}
		return -1
	}
	return -1
}

func (b *Bridge) handleSessionRollback(ctx context.Context, raw json.RawMessage) (any, error) {
	var p acp.SessionRollbackParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
	}
	sid := strings.TrimSpace(p.SessionID)
	if sid == "" {
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId is required"}
	}
	sess := b.lookupSession(sid)
	if sess == nil || b.codexPeer == nil {
		return acp.SessionRollbackResult{Handled: false}, nil
	}

	sess.mu.Lock()
	if sess.activeTurn != nil {
		sess.mu.Unlock()
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "cannot rollback while turn is active"}
	}
	cut := -1
	if sess.persistent { // the official subscription's thread is ephemeral: Codex cannot revert it
		cut = sess.cutFor(p)
	}
	beforeTurn := ""
	if cut >= 0 {
		for _, t := range sess.turns[cut:] {
			if t.turnID != "" {
				beforeTurn = t.turnID
				break
			}
		}
	}
	threadID := sess.threadID
	sess.mu.Unlock()

	if cut < 0 {
		return acp.SessionRollbackResult{Handled: false}, nil
	}
	newPath := ""
	if beforeTurn != "" {
		var res struct {
			Thread struct {
				Path string `json:"path"`
			} `json:"thread"`
		}
		if err := b.codexPeer.Call(ctx, "thread/revert", map[string]any{
			"threadId":     threadID,
			"beforeTurnId": beforeTurn,
		}, &res); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "Codex 没能在原线程里退回：" + err.Error()}
		}
		newPath = strings.TrimSpace(res.Thread.Path)
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.turns = sess.turns[:cut]
	if beforeTurn == "" {
		return acp.SessionRollbackResult{Handled: true}, nil
	}
	if newPath != "" {
		sess.rolloutPath = newPath // a revert writes the kept history into a new file
	}
	sess.lastTurnID = ""
	for _, t := range sess.turns {
		if t.turnID != "" {
			sess.lastTurnID = t.turnID
		}
	}
	sess.recentSummaries = summaryHistory{} // never carry a reverted branch into a new summary
	sess.lastContextUsed = 0                // not known again until the next request
	return acp.SessionRollbackResult{Handled: true}, nil
}
