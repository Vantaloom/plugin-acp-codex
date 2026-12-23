package bridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// L75 danger reflection for Codex (gateway / direct tracks; the official subscription's auto mode is Codex's own).
// The app-server has the fork built in: `thread/sample` asks for "one model response on an ephemeral fork that
// inherits the source's configuration and context" — Codex copies the thread itself (allowed mid-turn with
// allowInProgressTurn), sends the prompt as one more user message on the same prefix, returns the text and the
// usage, and never lets the response act (a tool call comes back as no text). Nothing is left for the bridge to
// delete: the fork is Codex's own ephemeral thread. It needs a persistent root thread, which is why gateway / direct
// threads are started non-ephemeral in the launch's throwaway CODEX_HOME. Codex caps a sample at 30 seconds.
//
// The call reflected on may be any that is waiting for the host: one of Codex's own waiting for approval, or one of
// Vantaloom's tools, whose danger check runs inside the call. It may be a sub-agent's: thread/sample refuses a thread
// that is not a root one, so there the bridge forks the sub-agent's thread itself (reflection_fork.go).

const codexSampleWait = 90 * time.Second

type threadSampleResponse struct {
	SourceTurnID      string  `json:"sourceTurnId"`
	ResponseID        string  `json:"responseId"`
	Text              *string `json:"text"`
	InputTokens       *int64  `json:"inputTokens"`
	CachedInputTokens *int64  `json:"cachedInputTokens"`
	OutputTokens      *int64  `json:"outputTokens"`
}

// reflectBySample answers one `_vantaloom/danger_reflection/ask`.
func (b *Bridge) reflectBySample(ctx context.Context, p acp.DangerReflectionParams) acp.DangerReflectionResult {
	sess := b.lookupSession(p.SessionID)
	if sess == nil {
		return acp.DangerReflectionResult{Unsupported: "unknown session"}
	}
	toolCallID := strings.TrimSpace(p.ToolCallID)
	threadID := sess.threadID
	if toolCallID != "" {
		threadID = b.waitingThread(toolCallID)
	}
	sess.mu.Lock()
	persistent := sess.persistent
	turnID := sess.lastTurnID
	busy := sess.activeTurn != nil
	if toolCallID != "" {
		turnID = ""
		if busy {
			turnID = sess.activeTurn.turnID
		}
	}
	sess.mu.Unlock()
	switch {
	case !persistent:
		return acp.DangerReflectionResult{Unsupported: "这个 Codex 线程是临时的（官方订阅档的自动模式是 Codex 自己的）"}
	case toolCallID == "" && (busy || turnID == ""):
		return acp.DangerReflectionResult{Unsupported: "这个会话此刻没有已完成的一轮可供反思"}
	case threadID == "":
		return acp.DangerReflectionResult{Unsupported: "这条调用已经不在等待了（执行完了，或者这一轮被停止了）"}
	case b.codexPeer == nil:
		return acp.DangerReflectionResult{Unsupported: "codex app-server 没有在运行"}
	}
	timeout := time.Duration(p.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = codexSampleWait
	}
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var res threadSampleResponse
	var err error
	if threadID != sess.threadID {
		res, err = b.askFork(sctx, sess, threadID, p.Question)
	} else {
		err = b.codexPeer.Call(sctx, "thread/sample", map[string]any{
			"threadId":            threadID,
			"expectedTurnId":      turnID,
			"allowInProgressTurn": toolCallID != "",
			"prompt":              p.Question,
		}, &res)
	}
	switch {
	case err != nil && ctx.Err() != nil:
		return acp.DangerReflectionResult{Error: "运行被停止"}
	case err != nil && errors.Is(sctx.Err(), context.DeadlineExceeded):
		return acp.DangerReflectionResult{Error: fmt.Sprintf("反思超时（%d 秒）", int(timeout.Seconds()))}
	case err != nil:
		return acp.DangerReflectionResult{Error: "Codex 没能回答：" + err.Error()}
	}
	return sampleResult(res, p.MaxOutputBytes)
}

// waiting marks a call as waiting for the host, in the thread that made it, until the returned func is called.
func (b *Bridge) waiting(threadID, callID string) func() {
	if callID == "" {
		return func() {}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.waitingCalls == nil {
		b.waitingCalls = map[string]string{}
	}
	b.waitingCalls[callID] = threadID
	return func() {
		b.mu.Lock()
		delete(b.waitingCalls, callID)
		b.mu.Unlock()
	}
}

func (b *Bridge) waitingThread(callID string) string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.waitingCalls[callID]
}

// sampleResult maps Codex's answer. No text means the model tried a tool call (Codex does not hand it out) or said
// nothing: the reply is empty and the caller's parser asks once more.
func sampleResult(res threadSampleResponse, maxBytes int) acp.DangerReflectionResult {
	if maxBytes <= 0 {
		maxBytes = 16 * 1024
	}
	out := acp.DangerReflectionResult{}
	if res.Text != nil {
		out.Text = *res.Text
		if len(out.Text) > maxBytes {
			out.Text = strings.ToValidUTF8(out.Text[:maxBytes], "")
		}
	}
	val := func(p *int64) uint64 {
		if p == nil || *p < 0 {
			return 0
		}
		return uint64(*p)
	}
	in, cached, output := val(res.InputTokens), val(res.CachedInputTokens), val(res.OutputTokens)
	if in+cached+output > 0 {
		// OpenAI counts cached input inside input; the host's usage keeps them apart.
		fresh := in
		if cached <= in {
			fresh = in - cached
		}
		out.Usage = &acp.TokenUsage{InputTokens: fresh, CachedReadTokens: cached, OutputTokens: output, TotalTokens: in + output}
	}
	return out
}
