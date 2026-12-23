package rollout

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Compaction is a `compacted` record of a rollout file: what Codex put in place of the history it folded away.
type Compaction struct {
	PreviousWindowID string // the window summarized by this compaction
	WindowID         string // the context window it opened, new for every compaction
	Summary          string // "" when Codex wrote none it can show (a compaction done by OpenAI's servers is encrypted)
}

// ErrNoCompaction: the rollout has no compacted record.
var ErrNoCompaction = errors.New("rollout has no compacted record")

// Codex puts this sentence in front of every summary it hands to the next context window (its SUMMARY_PREFIX).
const codexSummaryPrefix = "Another language model started to solve this problem and produced a summary of its thinking process."

var compactedMark = []byte(`"type":"compacted"`)

// LastCompaction reads the newest compacted record of a rollout file. It reads from the end: the record sits near it
// right after a compaction, while a long task's file reaches hundreds of MB.
func LastCompaction(path string) (Compaction, error) {
	f, err := os.Open(path)
	if err != nil {
		return Compaction{}, err
	}
	defer f.Close()
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return Compaction{}, err
	}
	const chunk = 256 * 1024
	var tail []byte // the bytes from pos on that belong to a line whose start is not read yet
	for pos := end; pos > 0; {
		n := min(int64(chunk), pos)
		pos -= n
		buf := make([]byte, n, int(n)+len(tail))
		if _, err := f.ReadAt(buf, pos); err != nil {
			return Compaction{}, err
		}
		buf = append(buf, tail...)
		for {
			i := bytes.LastIndexByte(buf, '\n')
			if i < 0 {
				break
			}
			if c, ok, err := parseCompacted(buf[i+1:]); ok || err != nil {
				return c, err
			}
			buf = buf[:i]
		}
		if len(buf) > maxLineBytes {
			return Compaction{}, fmt.Errorf("rollout line longer than %d bytes", maxLineBytes)
		}
		tail = buf
	}
	if c, ok, err := parseCompacted(tail); ok || err != nil {
		return c, err
	}
	return Compaction{}, ErrNoCompaction
}

func parseCompacted(line []byte) (Compaction, bool, error) {
	if !bytes.Contains(line[:min(len(line), 256)], compactedMark) {
		return Compaction{}, false, nil
	}
	var rec struct {
		Type    string `json:"type"`
		Payload struct {
			Message          string `json:"message"`
			WindowID         string `json:"window_id"`
			PreviousWindowID string `json:"previous_window_id"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(line, &rec); err != nil {
		return Compaction{}, false, fmt.Errorf("read the compacted record: %w", err)
	}
	if rec.Type != "compacted" {
		return Compaction{}, false, nil
	}
	summary := strings.TrimSpace(rec.Payload.Message)
	if strings.HasPrefix(summary, codexSummaryPrefix) {
		if _, rest, ok := strings.Cut(summary, "\n"); ok {
			summary = strings.TrimSpace(rest)
		}
	}
	return Compaction{WindowID: rec.Payload.WindowID, PreviousWindowID: rec.Payload.PreviousWindowID, Summary: summary}, true, nil
}
