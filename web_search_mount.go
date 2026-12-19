package main

import (
	"net/url"
	"strings"
)

// Who searches the web and reads pages for Codex, per connection mode (H11,
// docs/research/v3-roadmap-2026-12/H-batch-2026-12-11-should.md). Codex searches natively (web_search, a Responses
// hosted tool) but has no page reader.
//
//   - official subscription: its own web_search; the web search plugin's reader is mounted;
//   - gateway: its own web_search — the gateway fulfils the hosted tool through the web search plugin — so the
//     plugin's search is left off the mount (one tool per job); its reader is on it;
//   - direct endpoint: the hosted tool runs only on OpenAI's own API. On any other endpoint web_search is switched off
//     (thread config web_search = "disabled") and the plugin's search mounted; the reader in every case.

const (
	pluginWebSearchTool = "vantaloom_web_search"
	pluginWebReadTool   = "vantaloom_web_read"
)

// nativeWebSearchWorks: the direct endpoint is OpenAI's own API, which runs the hosted web_search tool.
func nativeWebSearchWorks(directURL string) bool {
	u, err := url.Parse(strings.TrimSpace(directURL))
	return err == nil && strings.EqualFold(u.Hostname(), "api.openai.com")
}
