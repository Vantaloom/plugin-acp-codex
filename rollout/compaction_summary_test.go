package rollout

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The record as codex 0.174 writes it (local compaction), shortened.
const compactedLine = `{"timestamp":"2026-12-23T08:33:23.711Z","ordinal":30,"type":"compacted","payload":{"message":"Another language model started to solve this problem and produced a summary of its thinking process. You also have access to the state of the tools that were used by that language model. Here is the summary produced by the other language model, use the information in this summary to assist with your own analysis:\nSUMMARY","replacement_history":[],"window_number":1,"window_id":"WINDOW"}}`

func compacted(window, summary string) string {
	return strings.NewReplacer("SUMMARY", summary, "WINDOW", window).Replace(compactedLine)
}

func writeRolloutLines(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLastCompactionReadsTheNewestSummary(t *testing.T) {
	filler := `{"type":"response_item","payload":{"text":"` + strings.Repeat("长", 200_000) + `"}}` // longer than a chunk
	quoted := `{"type":"response_item","payload":{"text":"a tool printed {\"type\":\"compacted\"}"}}`
	p := writeRolloutLines(t, `{"type":"session_meta","payload":{}}`, compacted("w1", "第一份"), filler, compacted("w2", `第二份\n第二行`), filler, quoted)
	got, err := LastCompaction(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.WindowID != "w2" || got.Summary != "第二份\n第二行" {
		t.Fatalf("got %+v", got)
	}
}

func TestLastCompactionWithoutSummaryOrRecord(t *testing.T) {
	p := writeRolloutLines(t, `{"type":"compacted","payload":{"message":"","window_id":"w1"}}`)
	if got, err := LastCompaction(p); err != nil || got.WindowID != "w1" || got.Summary != "" {
		t.Fatalf("a compaction without a readable summary: %+v, %v", got, err)
	}
	p = writeRolloutLines(t, `{"type":"session_meta","payload":{}}`, `{"type":"response_item","payload":{}}`)
	if _, err := LastCompaction(p); !errors.Is(err, ErrNoCompaction) {
		t.Fatalf("no record: %v", err)
	}
}
