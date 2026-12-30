package main

// Who searches the web and reads pages for Codex, per connection mode (H11,
// docs/research/v3-roadmap-2026-12/H-batch-2026-12-11-should.md). Codex searches natively (web_search, a Responses
// hosted tool) but has no page reader.
//
//   - official subscription: its own web_search; the web search plugin's reader is mounted;
//   - gateway: its own web_search — the gateway fulfils the hosted tool through the web search plugin — so the
//     plugin's search is left off the mount (one tool per job); its reader is on it;
//   - direct endpoint: Codex chooses unless the user disables hosted search or selects Chat.

const (
	pluginWebSearchTool = "vantaloom_web_search"
	pluginWebReadTool   = "vantaloom_web_read"
)
