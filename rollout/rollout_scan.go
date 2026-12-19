// Package rollout implements the OpenAI Codex `rollout-*.jsonl` codec (`codex-rs` v0.172+): list, import, export.
package rollout

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/fsutil"
)

var uuidLikeRe = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// NewUUIDv7Like generates a valid RFC 4122 / v7-sortable lowercase UUID string accepted by `codex-rs` `ThreadId`.
func NewUUIDv7Like(tsMs int64) string {
	if tsMs <= 0 {
		tsMs = time.Now().UnixMilli()
	}
	var rnd [10]byte
	_, _ = rand.Read(rnd[:])
	var u [16]byte
	u[0] = byte(tsMs >> 40)
	u[1] = byte(tsMs >> 32)
	u[2] = byte(tsMs >> 24)
	u[3] = byte(tsMs >> 16)
	u[4] = byte(tsMs >> 8)
	u[5] = byte(tsMs)
	u[6] = 0x70 | (rnd[0] & 0x0f)
	u[7] = rnd[1]
	u[8] = 0x80 | (rnd[2] & 0x3f)
	copy(u[9:], rnd[3:10])

	h := hex.EncodeToString(u[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// NormalizeOrMintUUID extracts a UUID from `candidate` if present, or mints a fresh v7 UUID.
func NormalizeOrMintUUID(candidate string) string {
	if m := uuidLikeRe.FindString(candidate); m != "" {
		return strings.ToLower(m)
	}
	return NewUUIDv7Like(time.Now().UnixMilli())
}

// SameWorkspacePathForOS compares two workspace paths using Vantaloom's shared cross-OS path normalization.
func SameWorkspacePathForOS(goos, a, b string) bool {
	return fsutil.SameWorkspacePathForOS(goos, a, b)
}

// DefaultCodexHome resolves `$CODEX_HOME` or `~/.codex`.
func DefaultCodexHome() string {
	if ch := strings.TrimSpace(os.Getenv("CODEX_HOME")); ch != "" {
		return ch
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), ".codex")
	}
	return filepath.Join(home, ".codex")
}

func isSyntheticCodexHarnessUserText(txt string) bool {
	trimmed := strings.TrimSpace(txt)
	if trimmed == "" {
		return true
	}
	prefixes := []string{
		"# AGENTS.md instructions for ",
		"<INSTRUCTIONS>",
		"<environment_context>",
		"<user_instructions>",
		"<permissions instructions>",
		"<collaboration_mode>",
		"<skills_instructions>",
		"<multi_agent_mode>",
		"<subagent_notification>",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(trimmed, p) {
			return true
		}
	}
	return false
}

func extractRealUserTextFromResponseItem(rawPayload json.RawMessage) (string, bool) {
	var item struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		InternalMeta *struct {
			ContentItemMetadata []struct {
				Provenance *struct {
					Type string `json:"type"`
				} `json:"provenance"`
			} `json:"content_item_metadata"`
		} `json:"internal_chat_message_metadata_passthrough"`
	}
	if json.Unmarshal(rawPayload, &item) != nil || item.Type != "message" || item.Role != "user" {
		return "", false
	}
	if item.InternalMeta != nil && len(item.InternalMeta.ContentItemMetadata) > 0 {
		if prov := item.InternalMeta.ContentItemMetadata[0].Provenance; prov != nil && prov.Type != "" && prov.Type != "user" {
			return "", false
		}
	}
	var parts []string
	for _, c := range item.Content {
		switch {
		case (c.Type == "input_text" || c.Type == "text") && !isSyntheticCodexHarnessUserText(c.Text):
			parts = append(parts, c.Text)
		case c.Type == "input_image" && len(parts) > 0:
			parts = append(parts, "[image]")
		}
	}
	joined := strings.TrimSpace(strings.Join(parts, "\n"))
	if joined == "" {
		return "", false
	}
	return joined, true
}
