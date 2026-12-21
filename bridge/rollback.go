package bridge

import (
	"context"
	"encoding/json"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

const methodSessionRollback = "session/rollback"

type sessionRollbackParams struct {
	SessionID       string   `json:"sessionId"`
	RoundID         string   `json:"roundId"`
	Inclusive       bool     `json:"inclusive"`
	RemainingRounds int      `json:"remainingRounds"`
	DroppedTurns    int      `json:"droppedTurns"`
	KeptRoundIDs    []string `json:"keptRoundIds,omitempty"`
}

type sessionRollbackResult struct {
	Handled bool `json:"handled"`
}

func (s *bridgedSession) recordCompletedRound(roundID string) {
	roundID = strings.TrimSpace(roundID)
	if roundID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.roundIDs) - 1; i >= 0; i-- {
		if s.roundIDs[i] == roundID {
			s.roundIDs = s.roundIDs[:i+1]
			return
		}
	}
	s.roundIDs = append(s.roundIDs, roundID)
}

func (s *bridgedSession) invalidateRollbackAnchors() {
	s.mu.Lock()
	s.roundIDs = nil
	s.mu.Unlock()
}

func (b *Bridge) handleSessionRollback(ctx context.Context, raw json.RawMessage) (any, error) {
	var p sessionRollbackParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
	}
	sid := strings.TrimSpace(p.SessionID)
	if sid == "" {
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId is required"}
	}
	sess := b.lookupSession(sid)
	if sess == nil || b.codexPeer == nil {
		return sessionRollbackResult{Handled: false}, nil
	}

	sess.mu.Lock()
	if sess.activeTurn != nil {
		sess.mu.Unlock()
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "cannot rollback while turn is active"}
	}
	// Require an exact 1:1 roundID match in the live uncompacted thread turn list;
	// never guess `numTurns` from `p.DroppedTurns` when anchors don't match (prevents silent over/under-deletion).
	numTurns := 0
	newLen := -1
	rid := strings.TrimSpace(p.RoundID)
	if rid != "" {
		for i := len(sess.roundIDs) - 1; i >= 0; i-- {
			if sess.roundIDs[i] == rid {
				cut := i + 1
				if p.Inclusive {
					cut = i
				}
				numTurns = len(sess.roundIDs) - cut
				newLen = cut
				break
			}
		}
	}
	threadID := sess.threadID
	sess.mu.Unlock()

	if newLen < 0 {
		return sessionRollbackResult{Handled: false}, nil
	}
	if numTurns == 0 {
		return sessionRollbackResult{Handled: true}, nil
	}

	// Official `codex app-server` v2 RPC: `thread/rollback` drops the last `numTurns` turns in-memory
	// while keeping the exact prior ResponseItems, reasoning encrypted_content, images, and prompt cache.
	var res map[string]any
	if err := b.codexPeer.Call(ctx, "thread/rollback", map[string]any{
		"threadId": threadID,
		"numTurns": numTurns,
	}, &res); err != nil {
		// Older Codex builds or post-compaction boundaries that reject thread/rollback degrade cleanly to cold restart.
		return sessionRollbackResult{Handled: false}, nil
	}

	sess.mu.Lock()
	if newLen >= 0 && newLen <= len(sess.roundIDs) {
		sess.roundIDs = sess.roundIDs[:newLen]
	}
	sess.mu.Unlock()
	return sessionRollbackResult{Handled: true}, nil
}
