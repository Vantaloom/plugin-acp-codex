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

func (b *Bridge) registerCodexTurnAndThreadNotifications() {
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
		if sess := b.lookupSession(p.ThreadID); sess != nil {
			sess.invalidateRollbackAnchors()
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

type codexModelEfforts struct {
	SupportedReasoningEfforts *[]struct {
		ReasoningEffort string `json:"reasoningEffort"`
	} `json:"supportedReasoningEfforts"`
	DefaultReasoningEffort string `json:"defaultReasoningEffort"`
}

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
