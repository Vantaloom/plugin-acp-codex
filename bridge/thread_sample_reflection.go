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
	sess.mu.Lock()
	persistent := sess.persistent
	toolCallID := strings.TrimSpace(p.ToolCallID)
	turnID := ""
	allowInProgress := false
	ready := false
	if toolCallID == "" {
		turnID = sess.lastTurnID
		ready = sess.activeTurn == nil && turnID != ""
	} else {
		if sess.activeTurn != nil {
			turnID = sess.activeTurn.turnID
		}
		allowInProgress = true
		ready = turnID != "" && sess.waitingPermission[toolCallID]
	}
	threadID := sess.threadID
	sess.mu.Unlock()
	switch {
	case !persistent:
		return acp.DangerReflectionResult{Unsupported: "这个 Codex 线程是临时的（官方订阅档的自动模式是 Codex 自己的）"}
	case !ready:
		if toolCallID == "" {
			return acp.DangerReflectionResult{Unsupported: "这个会话此刻没有已完成的一轮可供反思"}
		}
		return acp.DangerReflectionResult{Unsupported: "这条调用此刻没有在等待执行"}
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
	err := b.codexPeer.Call(sctx, "thread/sample", map[string]any{
		"threadId":            threadID,
		"expectedTurnId":      turnID,
		"allowInProgressTurn": allowInProgress,
		"prompt":              p.Question,
	}, &res)
	switch {
	case err != nil && ctx.Err() != nil:
		return acp.DangerReflectionResult{Error: "运行被停止"}
	case err != nil && errors.Is(sctx.Err(), context.DeadlineExceeded):
		return acp.DangerReflectionResult{Error: fmt.Sprintf("反思超时（%d 秒）", int(timeout.Seconds()))}
	case err != nil:
		return acp.DangerReflectionResult{Error: "codex thread/sample: " + err.Error()}
	}
	return sampleResult(res, p.MaxOutputBytes)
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
