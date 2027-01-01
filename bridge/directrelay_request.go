package bridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	mgv1 "vantaloom.dev/proto/gen/vantaloom/plugins/model_gateway/v1"
	"vantaloom.dev/sdk/go/llmwire"
)

type codexResponsesReq struct {
	PreviousResponseID *string           `json:"previous_response_id"`
	Conversation       json.RawMessage   `json:"conversation"`
	Metadata           json.RawMessage   `json:"metadata"`
	User               string            `json:"user"`
	SafetyIdentifier   string            `json:"safety_identifier"`
	PromptCacheKey     string            `json:"prompt_cache_key"`
	ServiceTier        string            `json:"service_tier"`
	ParallelToolCalls  *bool             `json:"parallel_tool_calls"`
	Store              *bool             `json:"store"`
	MaxOutputTokens    *int              `json:"max_output_tokens"`
	Temperature        *float64          `json:"temperature"`
	TopP               *float64          `json:"top_p"`
	Model              string            `json:"model"`
	Instructions       string            `json:"instructions"`
	Input              json.RawMessage   `json:"input"`
	Tools              []json.RawMessage `json:"tools"`
	Reasoning          *struct {
		Effort any `json:"effort"`
	} `json:"reasoning"`
}

func extractCodexImagePartURL(pm map[string]any) string {
	switch iv := pm["image_url"].(type) {
	case string:
		if strings.TrimSpace(iv) != "" {
			return strings.TrimSpace(iv)
		}
	case map[string]any:
		if u, _ := iv["url"].(string); strings.TrimSpace(u) != "" {
			return strings.TrimSpace(u)
		}
	}
	if u, _ := pm["url"].(string); strings.TrimSpace(u) != "" {
		return strings.TrimSpace(u)
	}
	return ""
}

func directRelayTools(raws []json.RawMessage) ([]map[string]any, []*mgv1.CanonicalToolDefinition, error) {
	var chatTools []map[string]any
	var defs []*mgv1.CanonicalToolDefinition
	addFunction := func(namespace, name, desc string, params json.RawMessage) {
		if len(bytes.TrimSpace(params)) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		chatTools = append(chatTools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        llmwire.FlattenToolName(namespace, name),
				"description": desc,
				"parameters":  params,
			},
		})
		defs = append(defs, &mgv1.CanonicalToolDefinition{Kind: mgv1.CanonicalToolKind_CANONICAL_TOOL_KIND_FUNCTION, Name: name, Namespace: namespace})
	}
	addCustom := func(namespace, name, desc string, format json.RawMessage) {
		chatTools = append(chatTools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        llmwire.FlattenToolName(namespace, name),
				"description": llmwire.CustomToolDescription(desc, string(format)),
				"parameters":  json.RawMessage(llmwire.CustomToolInputSchema),
			},
		})
		defs = append(defs, &mgv1.CanonicalToolDefinition{Kind: mgv1.CanonicalToolKind_CANONICAL_TOOL_KIND_CUSTOM, Name: name, Namespace: namespace})
	}
	type rawTool struct {
		Type        string            `json:"type"`
		Name        string            `json:"name"`
		Description string            `json:"description"`
		Parameters  json.RawMessage   `json:"parameters"`
		Format      json.RawMessage   `json:"format"`
		Tools       []json.RawMessage `json:"tools"`
		Function    *struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	for _, raw := range raws {
		var t rawTool
		if json.Unmarshal(raw, &t) != nil {
			continue
		}
		switch t.Type {
		case "", "function":
			name, desc, params := strings.TrimSpace(t.Name), t.Description, t.Parameters
			if name == "" && t.Function != nil {
				name, desc, params = strings.TrimSpace(t.Function.Name), t.Function.Description, t.Function.Parameters
			}
			if name != "" {
				addFunction("", name, desc, params)
			}
		case "custom":
			if strings.TrimSpace(t.Name) != "" {
				addCustom("", t.Name, t.Description, t.Format)
			}
		case "namespace":
			for _, rawMember := range t.Tools {
				var m rawTool
				if json.Unmarshal(rawMember, &m) != nil || strings.TrimSpace(m.Name) == "" {
					continue
				}
				switch m.Type {
				case "custom":
					addCustom(t.Name, m.Name, m.Description, m.Format)
				case "", "function":
					addFunction(t.Name, m.Name, m.Description, m.Parameters)
				}
			}
		case "tool_search", "web_search", "web_search_preview":
		default:
			return nil, nil, fmt.Errorf("工具 `%s` 在 OpenAI Chat Completions 里没有对应 / tool `%s` has no counterpart in OpenAI Chat Completions", t.Type, t.Type)
		}
	}
	if _, err := llmwire.WireToolNames(defs); err != nil {
		return nil, nil, err
	}
	return chatTools, defs, nil
}

func placeDirectSystemTurns(msgs []map[string]any) []map[string]any {
	var leading []string
	out := make([]map[string]any, 0, len(msgs)+1)
	sawAssistant := false
	for _, m := range msgs {
		role, _ := m["role"].(string)
		if role == "assistant" {
			sawAssistant = true
		}
		if role != "system" {
			out = append(out, m)
			continue
		}
		text, _ := m["content"].(string)
		if strings.TrimSpace(text) == "" {
			continue
		}
		if !sawAssistant {
			leading = append(leading, text)
			continue
		}
		out = append(out, map[string]any{"role": "user", "content": llmwire.SystemReminderOpen + text + llmwire.SystemReminderClose})
	}
	if len(leading) > 0 {
		out = append([]map[string]any{{"role": "system", "content": strings.Join(leading, "\n\n")}}, out...)
	}
	return out
}

func buildChatV1FromCodexResponses(in codexResponsesReq, stripExtras bool) ([]byte, string, []*mgv1.CanonicalToolDefinition, error) {
	model := strings.TrimSpace(in.Model)
	if idx := strings.Index(model, "::"); idx >= 0 && idx+2 < len(model) {
		model = model[idx+2:]
	}
	tools, defs, err := directRelayTools(in.Tools)
	if err != nil {
		return nil, model, nil, err
	}
	var msgs []map[string]any
	if strings.TrimSpace(in.Instructions) != "" {
		msgs = append(msgs, map[string]any{
			"role":    "system",
			"content": in.Instructions,
		})
	}

	appendToolCall := func(tcObj map[string]any) {
		if len(msgs) > 0 && msgs[len(msgs)-1]["role"] == "assistant" {
			lastMsg := msgs[len(msgs)-1]
			if existing, ok := lastMsg["tool_calls"].([]map[string]any); ok {
				lastMsg["tool_calls"] = append(existing, tcObj)
				return
			}
			if existing, _ := lastMsg["content"].(string); existing != "" || lastMsg["tool_calls"] == nil {
				lastMsg["tool_calls"] = []map[string]any{tcObj}
				return
			}
		}
		msgs = append(msgs, map[string]any{
			"role":       "assistant",
			"content":    nil,
			"tool_calls": []map[string]any{tcObj},
		})
	}

	var asStr string
	if json.Unmarshal(in.Input, &asStr) == nil && asStr != "" {
		msgs = append(msgs, map[string]any{"role": "user", "content": asStr})
	} else {
		var items []map[string]any
		_ = json.Unmarshal(in.Input, &items)
		var toolImages []map[string]any
		for idx, item := range items {
			iType, _ := item["type"].(string)
			role, _ := item["role"].(string)
			switch {
			case iType == "function_call" || iType == "custom_tool_call":
				callID, _ := item["call_id"].(string)
				if callID == "" {
					callID, _ = item["id"].(string)
				}
				if callID == "" {
					callID = fmt.Sprintf("call_%d", idx)
				}
				name, _ := item["name"].(string)
				namespace, _ := item["namespace"].(string)
				var args string
				if iType == "custom_tool_call" {
					input, _ := item["input"].(string)
					args = llmwire.WrapCustomToolInput(input)
				} else {
					args, _ = item["arguments"].(string)
				}
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				appendToolCall(map[string]any{
					"id":   callID,
					"type": "function",
					"function": map[string]any{
						"name":      llmwire.FlattenToolName(namespace, name),
						"arguments": args,
					},
				})

			case iType == "function_call_output" || iType == "custom_tool_call_output":
				callID, _ := item["call_id"].(string)
				text, images := toolOutputParts(item["output"])
				if strings.TrimSpace(callID) == "" {
					msgs = append(msgs, map[string]any{"role": "user", "content": text})
				} else {
					msgs = append(msgs, map[string]any{"role": "tool", "tool_call_id": callID, "content": text})
				}
				toolImages = append(toolImages, images...)
				// The results of one step stay together: their images follow the last of them.
				if len(toolImages) > 0 && !followedByToolOutput(items, idx) {
					msgs = append(msgs, map[string]any{"role": "user", "content": toolImages})
					toolImages = nil
				}

			case iType == "agent_message":
				author, _ := item["author"].(string)
				recipient, _ := item["recipient"].(string)
				msgs = append(msgs, map[string]any{"role": "user", "content": fmt.Sprintf("[agent message from %s to %s]\n%s", author, recipient, codexItemText(item["content"]))})

			case role != "" || iType == "message":
				if role == "" {
					role = "user"
				}
				if role == "developer" {
					role = "system"
				}
				switch c := item["content"].(type) {
				case string:
					msgs = append(msgs, map[string]any{"role": role, "content": c})
				case []any:
					var textBuf strings.Builder
					var multiParts []map[string]any
					hasImage := false
					for _, part := range c {
						pm, _ := part.(map[string]any)
						if pm == nil {
							continue
						}
						pType, _ := pm["type"].(string)
						switch pType {
						case "input_image", "image", "image_url":
							if imgURL := extractCodexImagePartURL(pm); imgURL != "" {
								hasImage = true
								multiParts = append(multiParts, map[string]any{
									"type":      "image_url",
									"image_url": map[string]any{"url": imgURL},
								})
							}
						default:
							if t, _ := pm["text"].(string); t != "" {
								textBuf.WriteString(t)
								multiParts = append(multiParts, map[string]any{
									"type": "text",
									"text": t,
								})
							}
						}
					}
					if hasImage && role == "user" {
						msgs = append(msgs, map[string]any{"role": role, "content": multiParts})
					} else {
						msgs = append(msgs, map[string]any{"role": role, "content": textBuf.String()})
					}
				}
			}
		}
	}
	msgs = placeDirectSystemTurns(msgs)

	payload := map[string]any{
		"model":    model,
		"messages": msgs,
		"stream":   true,
	}
	if !stripExtras {
		payload["stream_options"] = map[string]any{"include_usage": true}
		if in.Reasoning != nil {
			if eff, ok := in.Reasoning.Effort.(string); ok {
				eff = strings.ToLower(strings.TrimSpace(eff))
				if eff == "xhigh" || eff == "max" {
					eff = "high"
				}
				if eff == "low" || eff == "medium" || eff == "high" {
					payload["reasoning_effort"] = eff
				}
			}
		}
	}
	if len(tools) > 0 {
		payload["tools"] = tools
	}
	// These request fields have a Chat Completions counterpart.
	for key, value := range map[string]string{
		"user": in.User, "safety_identifier": in.SafetyIdentifier,
		"prompt_cache_key": in.PromptCacheKey, "service_tier": in.ServiceTier,
	} {
		if value != "" {
			payload[key] = value
		}
	}
	if len(in.Metadata) > 0 {
		payload["metadata"] = in.Metadata
	}
	if in.ParallelToolCalls != nil && len(tools) > 0 {
		payload["parallel_tool_calls"] = *in.ParallelToolCalls
	}
	if in.Store != nil {
		payload["store"] = *in.Store
	}
	if in.MaxOutputTokens != nil {
		payload["max_completion_tokens"] = *in.MaxOutputTokens
	}
	if in.Temperature != nil {
		payload["temperature"] = *in.Temperature
	}
	if in.TopP != nil {
		payload["top_p"] = *in.TopP
	}
	raw, err := json.Marshal(payload)
	return raw, model, defs, err
}

// toolOutputParts splits a tool result into its text and its images. Chat Completions takes only text in a tool message,
// so the images go into a user message right after it.
func toolOutputParts(output any) (string, []map[string]any) {
	var parts []any
	switch v := output.(type) {
	case string:
		return v, nil
	case []any:
		parts = v
	default:
		raw, _ := json.Marshal(v)
		return string(raw), nil
	}
	var texts []string
	var images []map[string]any
	for _, part := range parts {
		pm, _ := part.(map[string]any)
		if url := extractCodexImagePartURL(pm); url != "" {
			images = append(images, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
		} else if t, ok := pm["text"].(string); ok {
			texts = append(texts, t)
		} else if raw, err := json.Marshal(part); err == nil {
			texts = append(texts, string(raw))
		}
	}
	if len(texts) == 0 && len(images) > 0 {
		texts = []string{"[image in the next message]"}
	}
	return strings.Join(texts, "\n"), images
}

func followedByToolOutput(items []map[string]any, idx int) bool {
	if idx+1 >= len(items) {
		return false
	}
	t, _ := items[idx+1]["type"].(string)
	return t == "function_call_output" || t == "custom_tool_call_output"
}

func codexItemText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, part := range c {
			if pm, _ := part.(map[string]any); pm != nil {
				t, _ := pm["text"].(string)
				if t == "" {
					// What an agent sends another is "encrypted" by OpenAI's API only; a chat endpoint's model wrote it in the clear.
					t, _ = pm["encrypted_content"].(string)
				}
				if t != "" {
					if b.Len() > 0 {
						b.WriteString("\n")
					}
					b.WriteString(t)
				}
			}
		}
		return b.String()
	}
	return ""
}
