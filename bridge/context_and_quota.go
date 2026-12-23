package bridge

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

type codexRateLimitWindowRaw struct {
	UsedPercent        *float64 `json:"usedPercent"`
	WindowDurationMins *uint32  `json:"windowDurationMins"`
	ResetsAt           *int64   `json:"resetsAt"`
}

type codexRateLimitSnapshotRaw struct {
	LimitID         string                   `json:"limitId"`
	LimitName       string                   `json:"limitName"`
	NormalModelSlug string                   `json:"normalModelSlug"`
	PlanType        string                   `json:"planType"`
	Primary         *codexRateLimitWindowRaw `json:"primary"`
	Secondary       *codexRateLimitWindowRaw `json:"secondary"`
}

func clampCodexPercent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return math.Round(v*10) / 10
}

func normalizeUnixToMs(ts int64) int64 {
	if ts <= 0 {
		return 0
	}
	if ts < 1_000_000_000_000 {
		return ts * 1000
	}
	return ts
}

func formatCodexWindowLabel(prefix string, mins uint32, fallback string) string {
	var base string
	switch {
	case mins == 300:
		base = "5 小时额度"
	case mins == 10080:
		base = "7 天额度"
	case mins > 0 && mins%1440 == 0:
		base = fmt.Sprintf("%d 天额度", mins/1440)
	case mins > 0 && mins%60 == 0:
		base = fmt.Sprintf("%d 小时额度", mins/60)
	case mins > 0:
		base = fmt.Sprintf("%d 分钟额度", mins)
	default:
		base = fallback
	}
	if strings.TrimSpace(prefix) != "" {
		return strings.TrimSpace(prefix) + " " + base
	}
	return base
}

func appendSnapshotWindows(out *[]acp.QuotaWindow, keyPrefix, labelPrefix string, snap codexRateLimitSnapshotRaw) {
	if snap.Primary != nil && snap.Primary.UsedPercent != nil {
		var mins uint32
		if snap.Primary.WindowDurationMins != nil {
			mins = *snap.Primary.WindowDurationMins
		}
		var resets int64
		if snap.Primary.ResetsAt != nil {
			resets = normalizeUnixToMs(*snap.Primary.ResetsAt)
		}
		*out = append(*out, acp.QuotaWindow{
			Key:                keyPrefix + "primary",
			Label:              formatCodexWindowLabel(labelPrefix, mins, "主窗口额度"),
			UsedPercent:        clampCodexPercent(*snap.Primary.UsedPercent),
			ResetsAtUnixMs:     resets,
			WindowDurationMins: mins,
		})
	}
	if snap.Secondary != nil && snap.Secondary.UsedPercent != nil {
		var mins uint32
		if snap.Secondary.WindowDurationMins != nil {
			mins = *snap.Secondary.WindowDurationMins
		}
		var resets int64
		if snap.Secondary.ResetsAt != nil {
			resets = normalizeUnixToMs(*snap.Secondary.ResetsAt)
		}
		*out = append(*out, acp.QuotaWindow{
			Key:                keyPrefix + "secondary",
			Label:              formatCodexWindowLabel(labelPrefix, mins, "周窗口额度"),
			UsedPercent:        clampCodexPercent(*snap.Secondary.UsedPercent),
			ResetsAtUnixMs:     resets,
			WindowDurationMins: mins,
		})
	}
}

// ParseCodexRateLimitsResponse decodes Codex `account/rateLimits/read` (`GetAccountRateLimitsResponse`)
// and `account/rateLimits/updated` (`AccountRateLimitsUpdatedNotification`) into normalized `QuotaWindow`s.
// Plans without a 5h primary window (`primary: null`) omit it cleanly without synthesizing a fake 0% bar.
func ParseCodexRateLimitsResponse(raw json.RawMessage) (acp.SessionQuotaResult, error) {
	var parsed struct {
		RateLimits          codexRateLimitSnapshotRaw            `json:"rateLimits"`
		RateLimitsByLimitID map[string]codexRateLimitSnapshotRaw `json:"rateLimitsByLimitId"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return acp.SessionQuotaResult{}, fmt.Errorf("decode codex rateLimits: %w", err)
	}

	res := acp.SessionQuotaResult{
		SubscriptionType: strings.TrimSpace(parsed.RateLimits.PlanType),
		FetchedAtUnixMs:  time.Now().UnixMilli(),
	}
	appendSnapshotWindows(&res.Windows, "", "", parsed.RateLimits)

	if len(parsed.RateLimitsByLimitID) > 0 {
		mainID := strings.ToLower(strings.TrimSpace(parsed.RateLimits.LimitID))
		if mainID == "" {
			mainID = "codex"
		}
		keys := make([]string, 0, len(parsed.RateLimitsByLimitID))
		for k := range parsed.RateLimitsByLimitID {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, cmp.Compare)
		for _, k := range keys {
			if strings.ToLower(strings.TrimSpace(k)) == mainID {
				continue
			}
			snap := parsed.RateLimitsByLimitID[k]
			if res.SubscriptionType == "" && strings.TrimSpace(snap.PlanType) != "" {
				res.SubscriptionType = strings.TrimSpace(snap.PlanType)
			}
			lbl := strings.TrimSpace(snap.LimitName)
			if lbl == "" {
				lbl = strings.TrimSpace(snap.NormalModelSlug)
			}
			if lbl == "" {
				lbl = k
			}
			appendSnapshotWindows(&res.Windows, "model:"+k+":", lbl, snap)
		}
	}
	return res, nil
}

func (b *Bridge) queryCodexQuotaFromAgent(ctx context.Context) (acp.SessionQuotaResult, error) {
	if err := b.ensureCodexAppServer(ctx); err != nil {
		return acp.SessionQuotaResult{}, &acp.RPCError{Code: acp.CodeInternalError, Message: err.Error()}
	}
	qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var raw json.RawMessage
	if err := b.codexPeer.Call(qCtx, "account/rateLimits/read", map[string]any{}, &raw); err != nil {
		return acp.SessionQuotaResult{}, &acp.RPCError{Code: acp.CodeInternalError, Message: "codex account/rateLimits/read failed: " + err.Error()}
	}
	res, pErr := ParseCodexRateLimitsResponse(raw)
	if pErr != nil {
		return acp.SessionQuotaResult{}, &acp.RPCError{Code: acp.CodeInternalError, Message: pErr.Error()}
	}
	return res, nil
}
