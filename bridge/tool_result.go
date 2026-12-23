package bridge

import (
	"encoding/json"
	"maps"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// toolOutcome is what a Vantaloom tool returned, on its way to Codex (images included) and to the row in the flow.
type toolOutcome struct {
	text      string
	images    []acp.ContentBlock
	isError   bool
	locations []acp.ToolCallLocation
}

func failedTool(text string) toolOutcome { return toolOutcome{text: text, isError: true} }

func parseToolResult(raw json.RawMessage) toolOutcome {
	var parsed struct {
		Content []acp.ContentBlock `json:"content"`
		IsError bool               `json:"isError"`
		Meta    struct {
			ToolLocations []acp.ToolCallLocation `json:"tool_locations"`
		} `json:"_meta"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return toolOutcome{text: string(raw)}
	}
	out := toolOutcome{isError: parsed.IsError, locations: parsed.Meta.ToolLocations}
	var texts []string
	for _, c := range parsed.Content {
		switch {
		case c.Type == "image" && c.Data != "":
			out.images = append(out.images, c)
		case c.Type == "resource":
			var res struct {
				Text     string `json:"text"`
				Blob     string `json:"blob"`
				MimeType string `json:"mimeType"`
			}
			_ = json.Unmarshal(c.Resource, &res)
			if res.Text != "" {
				texts = append(texts, res.Text)
			} else if res.Blob != "" && strings.HasPrefix(res.MimeType, "image/") {
				out.images = append(out.images, acp.ContentBlock{Type: "image", MimeType: res.MimeType, Data: res.Blob})
			}
		case c.Text != "":
			texts = append(texts, c.Text)
		}
	}
	out.text = strings.Join(texts, "\n")
	return out
}

// dynamicToolContent is the result as Codex takes it from a dynamic tool.
func (o toolOutcome) dynamicToolContent() []map[string]any {
	var items []map[string]any
	if o.text != "" || len(o.images) == 0 {
		items = append(items, map[string]any{"type": "inputText", "text": o.text})
	}
	for _, im := range o.images {
		mime := strings.TrimSpace(im.MimeType)
		if mime == "" {
			mime = "image/png"
		}
		items = append(items, map[string]any{"type": "inputImage", "imageUrl": "data:" + mime + ";base64," + im.Data})
	}
	return items
}

// mcpResult is the result as Codex takes it from an MCP server.
func (o toolOutcome) mcpResult() map[string]any {
	content := make([]acp.ContentBlock, 0, 1+len(o.images))
	if o.text != "" || len(o.images) == 0 {
		content = append(content, acp.TextBlock(o.text))
	}
	return map[string]any{"content": append(content, o.images...), "isError": o.isError}
}

// rowUpdate is the result as the flow shows it. The images stay out: the host made them and shows them from the file.
func (o toolOutcome) rowUpdate(callID, toolName string) map[string]any {
	status := "completed"
	if o.isError {
		status = "failed"
	}
	rawOut, _ := json.Marshal(o.text)
	upd := map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    callID,
		"status":        status,
		"rawOutput":     json.RawMessage(rawOut),
		"content":       []acp.ToolCallContent{{Type: "content", Content: &acp.ContentBlock{Type: "text", Text: o.text}}},
		"_meta":         map[string]any{"toolName": toolName},
	}
	if len(o.locations) > 0 {
		upd["locations"] = o.locations
	}
	return upd
}

// mcpRowOutput is what the flow keeps of a call to an MCP server of the user's: its result without the images' bytes,
// or why it failed.
func mcpRowOutput(item map[string]any) any {
	result, _ := item["result"].(map[string]any)
	if result == nil {
		if e, _ := item["error"].(map[string]any); e != nil {
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": e["message"]}}, "isError": true}
		}
		return item["result"]
	}
	content, _ := result["content"].([]any)
	kept := make([]any, 0, len(content))
	for _, c := range content {
		if block, _ := c.(map[string]any); block["type"] == "image" {
			c = map[string]any{"type": "image", "mimeType": block["mimeType"]}
		}
		kept = append(kept, c)
	}
	out := maps.Clone(result)
	out["content"] = kept
	return out
}
