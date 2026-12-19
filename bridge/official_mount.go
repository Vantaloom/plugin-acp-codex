package bridge

import (
	"encoding/json"
	"strings"
)

// officialMCPServer is Vantaloom's MCP server as an `mcp_servers` entry (official subscription, G6); nil without one.
func (b *Bridge) officialMCPServer() map[string]any {
	url := strings.TrimSpace(b.opts.MCPURL)
	if url == "" {
		return nil
	}
	entry := map[string]any{"url": url}
	var headers map[string]string
	if raw := strings.TrimSpace(b.opts.MCPHeadersJSON); raw != "" && json.Unmarshal([]byte(raw), &headers) == nil && len(headers) > 0 {
		entry["http_headers"] = headers
	}
	return entry
}
