package bridge

import (
	"strings"
	"testing"
	"vantaloom.dev/plugins/acp-codex/rollout"
)

func TestConsecutiveSummaryHistory(t *testing.T) {
	var h summaryHistory
	put := func(id, prev, text string) {
		h.record(rollout.Compaction{WindowID: id, PreviousWindowID: prev, Summary: text})
	}
	put("a", "", "first milestone")
	put("b", "a", "second milestone")
	put("c", "b", "second milestone")
	if h.earlier != "first milestone" {
		t.Fatal(h)
	}
	put("d", "unrelated", "new branch")
	if h.earlier != "" {
		t.Fatal("different branch", h)
	}
	put("e", "d", "")
	put("f", "e", "restart")
	if h.earlier != "" {
		t.Fatal("unreadable summary", h)
	}
	for i := 0; i < 20; i++ {
		id := string(rune('A' + i))
		put(id, h.window, strings.Repeat(id, 500))
		if len(h.earlier) > earlierSummaryBudget {
			t.Fatal("unbounded history")
		}
	}
}
