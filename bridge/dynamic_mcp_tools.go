package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/llmwire"
)

type bridgedMCPTool struct {
	Spec     acp.ToolSpec
	CodexKey string
	Server   acp.McpServerSpec
	ACPKind  string
}

func sanitizeCodexToolName(name string) string {
	var sb strings.Builder
	for i := 0; i < len(name) && sb.Len() < 128; i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			sb.WriteByte(c)
		} else {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}

func classifyACPToolKind(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "exec") || strings.Contains(lower, "run") || strings.Contains(lower, "kill"):
		return "execute"
	case strings.Contains(lower, "delete") || strings.Contains(lower, "remove"):
		return "delete"
	case strings.Contains(lower, "edit") || strings.Contains(lower, "write") || strings.Contains(lower, "replace") || strings.Contains(lower, "patch") || strings.Contains(lower, "create"):
		return "edit"
	case strings.Contains(lower, "read") || strings.Contains(lower, "process_output"):
		return "read"
	case strings.Contains(lower, "glob") || strings.Contains(lower, "grep") || strings.Contains(lower, "search"):
		return "search"
	default:
		return "execute"
	}
}

func isBuiltinExecToolName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "vantaloom_exec", "vantaloom_process_output", "vantaloom_process_input", "vantaloom_process_kill":
		return true
	}
	return false
}

// codexUpdatePlanConfigKey switches on Codex's native update_plan tool (a thread/start config override).
const codexUpdatePlanConfigKey = "tools.update_plan.enabled"

func isBuiltinWorkspaceToolName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "vantaloom_read_file", "vantaloom_write_file", "vantaloom_edit_file",
		"vantaloom_glob", "vantaloom_grep", "vantaloom_exec",
		"vantaloom_process_output", "vantaloom_process_input", "vantaloom_process_kill":
		return true
	}
	return false
}

// isVantaloomBrowserToolName: the browser plugin's agent tools are Vantaloom MCP tools, and the official-subscription
// track mounts no Vantaloom tools (CLAUDE.md) until the user decides otherwise (L19 spec Q1).
func isVantaloomBrowserToolName(name string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(name)), "vantaloom_browser_")
}

func (b *Bridge) discoverDynamicTools(ctx context.Context, servers []acp.McpServerSpec) (map[string]bridgedMCPTool, []map[string]any, error) {
	toolMap := make(map[string]bridgedMCPTool)
	var specs []map[string]any

	for _, srv := range servers {
		var list []acp.ToolSpec
		if srv.Type == "acp" || srv.ServerID != "" {
			_, _ = b.callMCPoverACP(ctx, "", "", srv.ServerID, "server/discover", json.RawMessage(`{}`))
			raw, err := b.callMCPoverACP(ctx, "", "", srv.ServerID, "tools/list", json.RawMessage(`{}`))
			if err != nil {
				return nil, nil, fmt.Errorf("MCP-over-ACP tools/list (%s): %w", srv.Name, err)
			}
			var res struct {
				Tools []acp.ToolSpec `json:"tools"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				return nil, nil, fmt.Errorf("decode MCP-over-ACP tools/list (%s): %w", srv.Name, err)
			}
			list = res.Tools
		} else if strings.TrimSpace(srv.URL) != "" {
			raw, err := b.callMCPoverHTTP(ctx, srv, "tools/list", json.RawMessage(`{}`))
			if err != nil {
				return nil, nil, fmt.Errorf("HTTP MCP tools/list (%s): %w", srv.URL, err)
			}
			var res struct {
				Tools []acp.ToolSpec `json:"tools"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				return nil, nil, fmt.Errorf("decode HTTP MCP tools/list (%s): %w", srv.URL, err)
			}
			list = res.Tools
		}

		for _, t := range list {
			key := sanitizeCodexToolName(t.Name)
			if key == "" {
				continue
			}
			var schema any = map[string]any{"type": "object", "properties": map[string]any{}}
			if len(bytes.TrimSpace(t.InputSchema)) > 0 {
				if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
					return nil, nil, fmt.Errorf("invalid inputSchema on MCP tool %q: %w", t.Name, err)
				}
			}
			toolMap[key] = bridgedMCPTool{
				Spec:     t,
				CodexKey: key,
				Server:   srv,
				ACPKind:  classifyACPToolKind(t.Name),
			}
			specs = append(specs, map[string]any{
				"type":        "function",
				"name":        key,
				"description": t.Description,
				"inputSchema": schema,
			})
		}
	}
	return toolMap, specs, nil
}

func (b *Bridge) invokeMCPTool(ctx context.Context, sessionID, callID string, bt bridgedMCPTool, argsJSON string) (string, bool, []acp.ToolCallLocation) {
	params, _ := json.Marshal(map[string]any{
		"name":      bt.Spec.Name,
		"arguments": json.RawMessage(argsJSON),
	})
	var raw json.RawMessage
	var err error
	if bt.Server.Type == "acp" || (bt.Server.ServerID != "" && bt.Server.URL == "") {
		raw, err = b.callMCPoverACP(ctx, sessionID, callID, bt.Server.ServerID, "tools/call", params)
	} else {
		raw, err = b.callMCPoverHTTP(ctx, bt.Server, "tools/call", params)
	}
	if err != nil {
		return err.Error(), true, nil
	}
	var parsed struct {
		Content []acp.ContentBlock `json:"content"`
		IsError bool               `json:"isError"`
		Meta    struct {
			ToolLocations []acp.ToolCallLocation `json:"tool_locations"`
		} `json:"_meta"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return string(raw), false, nil
	}
	var parts []string
	for _, c := range parsed.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n"), parsed.IsError, parsed.Meta.ToolLocations
}

func (b *Bridge) callMCPoverACP(ctx context.Context, sessionID, callID, serverID, method string, params json.RawMessage) (json.RawMessage, error) {
	reqID, _ := json.Marshal(b.mcpSeq.Add(1))
	var wrapper struct {
		Result json.RawMessage `json:"result"`
		Error  *acp.RPCError   `json:"error"`
	}
	err := b.acpPeer.Call(ctx, acp.MethodMCPMessage, acp.McpOverAcpParams{
		ServerID:   serverID,
		SessionID:  sessionID,
		ToolCallID: callID,
		RequestID:  reqID,
		Method:     method,
		Params:     params,
	}, &wrapper)
	if err != nil {
		return nil, err
	}
	if wrapper.Error != nil {
		return nil, wrapper.Error
	}
	return wrapper.Result, nil
}

func extractJSONRPCFromSSEOrRaw(contentType string, rawBytes []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(rawBytes)
	isSSE := strings.Contains(strings.ToLower(contentType), "text/event-stream") ||
		bytes.HasPrefix(trimmed, []byte("event:")) ||
		bytes.HasPrefix(trimmed, []byte("data:"))
	if !isSSE {
		return trimmed, nil
	}
	var lastJSON []byte
	err := llmwire.ReadSSEStream(bytes.NewReader(rawBytes), 0, func(_ string, data []byte) error {
		d := bytes.TrimSpace(data)
		if len(d) > 0 && d[0] == '{' {
			var probe map[string]json.RawMessage
			if json.Unmarshal(d, &probe) == nil {
				if _, hasRes := probe["result"]; hasRes {
					lastJSON = append([]byte(nil), d...)
				} else if _, hasErr := probe["error"]; hasErr {
					lastJSON = append([]byte(nil), d...)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(lastJSON) == 0 {
		return nil, fmt.Errorf("no JSON-RPC response payload found in MCP text/event-stream")
	}
	return lastJSON, nil
}

func (b *Bridge) callMCPoverHTTP(ctx context.Context, srv acp.McpServerSpec, method string, params json.RawMessage) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      b.mcpSeq.Add(1),
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for _, h := range srv.Headers {
		if strings.TrimSpace(h.Name) != "" {
			req.Header.Set(h.Name, h.Value)
		}
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d from MCP endpoint %s: %s", resp.StatusCode, srv.URL, strings.TrimSpace(string(respBytes)))
	}
	payloadBytes, err := extractJSONRPCFromSSEOrRaw(resp.Header.Get("Content-Type"), respBytes)
	if err != nil {
		return nil, err
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *acp.RPCError   `json:"error"`
	}
	if err := json.Unmarshal(payloadBytes, &env); err != nil {
		return nil, err
	}
	if env.Error != nil {
		return nil, env.Error
	}
	return env.Result, nil
}
