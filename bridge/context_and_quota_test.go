package bridge

import (
	"encoding/json"
	"testing"
)

func TestParseCodexRateLimitsResponse_StandardModelBucketsAndNoPrimary(t *testing.T) {
	raw := json.RawMessage(`{
		"rateLimits": {
			"limitId": "codex",
			"planType": "pro",
			"primary": {"usedPercent": 22.5, "windowDurationMins": 300, "resetsAt": 1796800000},
			"secondary": {"usedPercent": 9.0, "windowDurationMins": 10080, "resetsAt": 1797200000}
		},
		"rateLimitsByLimitId": {
			"codex": {
				"limitId": "codex",
				"planType": "pro",
				"primary": {"usedPercent": 22.5, "windowDurationMins": 300, "resetsAt": 1796800000}
			},
			"codex_spark": {
				"limitId": "codex_spark",
				"limitName": "GPT-5.3-Codex-Spark",
				"primary": null,
				"secondary": {"usedPercent": 45.0, "windowDurationMins": 10080, "resetsAt": 1797200000}
			}
		}
	}`)
	res, err := ParseCodexRateLimitsResponse(raw)
	if err != nil {
		t.Fatalf("ParseCodexRateLimitsResponse: %v", err)
	}
	if res.SubscriptionType != "pro" || len(res.Windows) != 3 {
		t.Fatalf("expected 3 windows (5h, 7d, spark 7d), got %+v", res)
	}
	if res.Windows[0].Label != "5 小时额度" || res.Windows[0].ResetsAtUnixMs != 1796800000*1000 {
		t.Fatalf("unexpected primary 5h window: %+v", res.Windows[0])
	}
	if res.Windows[1].Label != "7 天额度" || res.Windows[1].ResetsAtUnixMs != 1797200000*1000 {
		t.Fatalf("unexpected secondary 7d window: %+v", res.Windows[1])
	}
	if res.Windows[2].Label != "GPT-5.3-Codex-Spark 7 天额度" || res.Windows[2].UsedPercent != 45.0 {
		t.Fatalf("unexpected model-specific spark window: %+v", res.Windows[2])
	}
}
