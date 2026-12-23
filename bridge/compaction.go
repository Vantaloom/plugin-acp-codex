package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"vantaloom.dev/plugins/acp-codex/rollout"
	"vantaloom.dev/sdk/go/acp"
)

// Context compaction, Codex's own (it reached its limit in the middle of a turn, trigger "codex") and the user's (/compact,
// trigger "manual"). What the host needs from it is the summary: without one it replays the whole history from before the
// compaction the next time the process starts. Codex only sends "a compaction happened", but it writes the summary into the
// thread's rollout file before it says so. The official subscription's thread has no such file, and a compaction done by
// OpenAI's servers comes back encrypted: then the event goes out without a summary.

const (
	compactionTriggerCodex  = "codex"
	compactionTriggerManual = "manual"
	// How long the record may take to appear in the rollout file after the notification.
	compactionRecordWait = 2 * time.Second
)

// onCompactionStarted: a contextCompaction item began on the user's thread (a sub-agent's own is not the conversation's).
func (b *Bridge) onCompactionStarted(threadID, itemID string) {
	sess := b.lookupSession(threadID)
	if sess == nil {
		return
	}
	sess.mu.Lock()
	manual := sess.activeTurn != nil && sess.activeTurn.compact
	if !manual {
		sess.openCompaction, sess.compactionPre = itemID, sess.lastContextUsed
	}
	sess.mu.Unlock()
	if manual {
		return // runCodexCompact reports it
	}
	b.emitACPUpdate(threadID, map[string]any{
		"sessionUpdate": "context_compaction",
		"toolCallId":    itemID,
		"title":         "正在压缩上下文…",
		"status":        "in_progress",
		"_meta":         map[string]any{"trigger": compactionTriggerCodex},
	})
}

func (b *Bridge) onCompactionCompleted(threadID, itemID string) {
	sess := b.lookupSession(threadID)
	if sess == nil {
		return
	}
	summary, err := sess.takeCompactionSummary()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[codex] the compaction's summary could not be read: %v\n", err)
	}
	sess.mu.Lock()
	manual := sess.activeTurn != nil && sess.activeTurn.compact
	if manual {
		sess.activeTurn.compactSummary = summary
	}
	pre, post := sess.compactionPre, sess.lastContextUsed
	meta := compactionMeta(compactionTriggerCodex, pre, post, summary)
	if !manual && summary != "" && sess.recentSummaries.earlier != "" {
		meta["earlierSummaries"] = sess.recentSummaries.earlier
	}
	sess.openCompaction, sess.compactionPre = "", 0
	sess.mu.Unlock()
	if manual {
		return
	}
	b.emitACPUpdate(threadID, map[string]any{
		"sessionUpdate": "context_compaction",
		"toolCallId":    itemID,
		"title":         "上下文已压缩",
		"status":        "completed",
		"_meta":         meta,
	})
}

// failOpenCompaction closes the row of a compaction whose turn ended without completing it: Codex sends no
// item/completed when the compaction request itself fails or the turn is stopped.
func (b *Bridge) failOpenCompaction(sess *bridgedSession, turnStatus, detail string) {
	sess.mu.Lock()
	itemID := sess.openCompaction
	sess.openCompaction, sess.compactionPre = "", 0
	sess.mu.Unlock()
	if itemID == "" {
		return
	}
	title := "上下文压缩失败"
	if turnStatus == "interrupted" {
		title = "上下文压缩已停止"
	}
	b.emitACPUpdate(sess.threadID, map[string]any{
		"sessionUpdate": "context_compaction",
		"toolCallId":    itemID,
		"title":         title,
		"detail":        detail,
		"status":        "failed",
		"_meta":         map[string]any{"trigger": compactionTriggerCodex},
	})
}

func compactionMeta(trigger string, pre, post uint64, summary string) map[string]any {
	meta := map[string]any{"trigger": trigger, "preTokens": pre, "postTokens": post}
	if summary != "" {
		meta["summary"] = summary
	}
	return meta
}

// Codex keeps recent user turns outside its summary. Consecutive automatic
// summaries can therefore omit facts recorded by a previous window. Keep only
// short summaries from the same branch for handoff, never the raw user turns.
const earlierSummaryBudget = 4096

type summaryHistory struct {
	window  string
	latest  string
	earlier string
}

func (h *summaryHistory) record(c rollout.Compaction) {
	if c.Summary == "" || c.WindowID == "" || len(c.Summary) > earlierSummaryBudget {
		*h = summaryHistory{}
		return
	}
	earlier := ""
	if h.window != "" && c.PreviousWindowID == h.window {
		earlier = h.earlier
		if !strings.Contains(c.Summary, h.latest) && !strings.Contains(earlier, h.latest) {
			if earlier != "" {
				earlier += "\n"
			}
			earlier += h.latest
		}
		for len(earlier) > earlierSummaryBudget {
			_, earlier, _ = strings.Cut(earlier, "\n")
		}
	}
	*h = summaryHistory{window: c.WindowID, latest: c.Summary, earlier: earlier}
}

// takeCompactionSummary reads the summary of the compaction that just completed. "" without an error: there is none to
// read (no rollout file, or an encrypted compaction).
func (s *bridgedSession) takeCompactionSummary() (string, error) {
	s.mu.Lock()
	path := s.rolloutPath
	s.mu.Unlock()
	if path == "" {
		return "", nil
	}
	deadline := time.Now().Add(compactionRecordWait)
	for {
		c, err := rollout.LastCompaction(path)
		if err == nil {
			s.mu.Lock()
			fresh := !s.seenCompactions[c.WindowID]
			if fresh {
				if s.seenCompactions == nil {
					s.seenCompactions = map[string]bool{}
				}
				s.seenCompactions[c.WindowID] = true
				if s.activeTurn != nil && s.activeTurn.compact {
					s.recentSummaries = summaryHistory{}
				} else {
					s.recentSummaries.record(c)
				}
			}
			s.mu.Unlock()
			if fresh {
				return c.Summary, nil
			}
			err = errors.New("the rollout only has earlier compactions")
		}
		if time.Now().After(deadline) {
			return "", err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// runCodexCompact compacts the thread for the user. roundID is the round of a typed /compact.
func (b *Bridge) runCodexCompact(ctx context.Context, sess *bridgedSession, roundID string) (acp.SessionCompactResult, error) {
	if b.codexPeer == nil {
		return acp.SessionCompactResult{}, &acp.RPCError{Code: acp.CodeInternalError, Message: "codex app-server is not connected"}
	}
	tw := &turnWaiter{
		compact:    true,
		cmdOutputs: make(map[string]*strings.Builder),
		doneCh:     make(chan turnResult, 1),
	}
	sess.noteCompactTurn(roundID)
	sess.mu.Lock()
	preUsed := sess.lastContextUsed
	sess.activeTurn = tw
	sess.mu.Unlock()

	defer func() {
		sess.mu.Lock()
		if sess.activeTurn == tw {
			sess.activeTurn = nil
		}
		sess.mu.Unlock()
	}()

	b.emitACPUpdate(sess.threadID, map[string]any{
		"sessionUpdate": "context_compaction",
		"title":         "正在压缩上下文…",
		"status":        "in_progress",
		"_meta":         map[string]any{"trigger": compactionTriggerManual, "preTokens": preUsed},
	})
	failed := func(title, detail string) {
		b.emitACPUpdate(sess.threadID, map[string]any{
			"sessionUpdate": "context_compaction",
			"title":         title,
			"detail":        detail,
			"status":        "failed",
			"_meta":         map[string]any{"trigger": compactionTriggerManual},
		})
	}

	if err := b.codexPeer.Call(ctx, "thread/compact/start", map[string]any{
		"threadId": sess.threadID,
	}, nil); err != nil {
		failed("上下文压缩失败", err.Error())
		return acp.SessionCompactResult{}, &acp.RPCError{Code: acp.CodeInternalError, Message: "codex thread/compact/start failed: " + err.Error()}
	}

	select {
	case res := <-tw.doneCh:
		switch res.status {
		case "interrupted":
			failed("上下文压缩已停止", "")
			return acp.SessionCompactResult{Compacted: false}, &acp.RPCError{Code: acp.CodeRequestCancelled, Message: "cancelled"}
		case "failed":
			msg := res.errMsg
			if msg == "" {
				msg = "Codex compaction failed"
			}
			failed("上下文压缩失败", msg)
			return acp.SessionCompactResult{}, &acp.RPCError{Code: acp.CodeInternalError, Message: msg}
		}
		sess.mu.Lock()
		postUsed := sess.lastContextUsed
		winTok := sess.lastContextWindow
		summary := tw.compactSummary
		sess.mu.Unlock()
		detail := ""
		if preUsed > 0 && postUsed > 0 && postUsed != preUsed {
			detail = fmt.Sprintf("%d -> %d tokens", preUsed, postUsed)
		}
		b.emitACPUpdate(sess.threadID, map[string]any{
			"sessionUpdate": "context_compaction",
			"title":         "上下文已压缩",
			"detail":        detail,
			"status":        "completed",
			"_meta":         compactionMeta(compactionTriggerManual, preUsed, postUsed, summary),
		})
		return acp.SessionCompactResult{
			Compacted:           true,
			PreTokens:           preUsed,
			PostTokens:          postUsed,
			ContextWindowTokens: winTok,
			SummaryMessage:      detail,
		}, nil

	case <-ctx.Done():
		// Stopped (the host cancels the request): interrupt Codex's compaction turn too, so it does not compact on
		// behind the user's back.
		sess.mu.Lock()
		turnID := tw.turnID
		sess.mu.Unlock()
		if turnID != "" {
			iCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = b.codexPeer.Call(iCtx, "turn/interrupt", map[string]any{"threadId": sess.threadID, "turnId": turnID}, nil)
			cancel()
		}
		failed("上下文压缩已停止", "")
		return acp.SessionCompactResult{Compacted: false}, &acp.RPCError{Code: acp.CodeRequestCancelled, Message: "cancelled"}
	}
}
