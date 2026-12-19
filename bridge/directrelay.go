package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	mgv1 "vantaloom.dev/proto/gen/vantaloom/plugins/model_gateway/v1"
	"vantaloom.dev/sdk/go/llmwire"
)

// directCodexRelay provides an in-process loopback (`127.0.0.1:0/v1`) adapter for `Codex` Dedicated Direct (`DirectTrack`).
// The endpoint's protocol is fixed by its address (L76 §6-12), never probed or switched at run time:
//   - an address ending in `/chat/completions` is an OpenAI v1 chat endpoint: Codex `/v1/responses` is translated to
//     `/v1/chat/completions` and back (parallel calls kept in one turn, freeform / namespace tools wrapped the way the
//     gateway does it with the shared llmwire pieces, `input_image`, reasoning deltas, mid-stream truncation);
//   - any other address is a Responses endpoint and is streamed straight through. If it answers that it has no
//     Responses API (404 / 405 / 501), the error says so and how to point at a chat endpoint instead.
type directCodexRelay struct {
	rawBaseURL    string
	apiKey        string
	headers       map[string]string
	client        *http.Client
	ln            net.Listener
	srv           *http.Server
	chatOnly      bool
	onRetry       func(attempt, maxRetries, httpStatus int, msg string)
	onTerminalErr func(httpStatus int, msg string)
}

// isChatCompletionsAddress: the direct endpoint was given as a chat-completions address.
func isChatCompletionsAddress(rawBaseURL string) bool {
	low := strings.ToLower(strings.TrimRight(strings.TrimSuffix(strings.TrimSpace(rawBaseURL), "#"), "/"))
	return strings.HasSuffix(low, "/chat/completions") || strings.HasSuffix(low, "/chat/completion")
}

func startDirectCodexRelay(rawBaseURL, apiKey, headersJSON string) (*directCodexRelay, error) {
	trimmed := strings.TrimSpace(rawBaseURL)
	if trimmed == "" {
		return nil, errors.New("direct codex relay requires a non-empty base URL")
	}
	var hdrs map[string]string
	if strings.TrimSpace(headersJSON) != "" {
		if err := json.Unmarshal([]byte(headersJSON), &hdrs); err != nil {
			return nil, err
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	r := &directCodexRelay{
		rawBaseURL: trimmed,
		apiKey:     strings.TrimSpace(apiKey),
		headers:    hdrs,
		client:     llmwire.UpstreamHTTPClientForTarget(trimmed, os.Getenv("VTL_OUTBOUND_PROXY_URL")),
		ln:         ln,
		chatOnly:   isChatCompletionsAddress(trimmed),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", r.handleModels)
	mux.HandleFunc("/models", r.handleModels)
	mux.HandleFunc("/v1/responses", r.handleResponses)
	mux.HandleFunc("/responses", r.handleResponses)
	r.srv = &http.Server{Handler: mux}
	go func() {
		_ = r.srv.Serve(ln)
	}()
	return r, nil
}

func (r *directCodexRelay) V1BaseURL() string {
	if r == nil || r.ln == nil {
		return ""
	}
	return "http://" + r.ln.Addr().String() + "/v1"
}

func (r *directCodexRelay) Close() {
	if r == nil {
		return
	}
	if r.srv != nil {
		_ = r.srv.Close()
	}
	if r.ln != nil {
		_ = r.ln.Close()
	}
}

func (r *directCodexRelay) applyHeaders(h http.Header) {
	h.Set("Content-Type", "application/json")
	if r.apiKey != "" {
		h.Set("Authorization", "Bearer "+r.apiKey)
	}
	for k, v := range r.headers {
		if strings.TrimSpace(k) != "" {
			h.Set(strings.TrimSpace(k), v)
		}
	}
}

func (r *directCodexRelay) handleModels(w http.ResponseWriter, req *http.Request) {
	modelsURL, _ := llmwire.NormalizeEndpointURL(r.rawBaseURL, "models")
	upReq, err := http.NewRequestWithContext(req.Context(), http.MethodGet, modelsURL, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.applyHeaders(upReq.Header)
	upReq.Header.Set("Accept", "application/json")
	resp, err := r.client.Do(upReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func isModelLevelNotFound404(errBody string) bool {
	trimmed := strings.TrimSpace(errBody)
	if trimmed == "" {
		return false
	}
	var parsed struct {
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(trimmed), &parsed) == nil && parsed.Error != nil {
		codeStr := strings.ToLower(fmt.Sprint(parsed.Error.Code))
		msgLow := strings.ToLower(parsed.Error.Message)
		if strings.Contains(codeStr, "model_not_found") || strings.Contains(codeStr, "model") {
			return true
		}
		if strings.Contains(msgLow, "model") &&
			(strings.Contains(msgLow, "not found") || strings.Contains(msgLow, "does not exist") || strings.Contains(msgLow, "not exist") || strings.Contains(msgLow, "unavailable")) {
			return true
		}
	}
	low := strings.ToLower(trimmed)
	return strings.Contains(low, "model_not_found")
}

func (r *directCodexRelay) handleResponses(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "websocket responses upgrade not supported on direct relay; use HTTP POST", http.StatusMethodNotAllowed)
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(req.Body, 32<<20))
	if err != nil {
		writeOpenAIJSONErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if r.chatOnly {
		r.translateResponsesViaChatV1(w, req.Context(), rawBody)
		return
	}

	respURL, _ := llmwire.NormalizeEndpointURL(r.rawBaseURL, "openai-responses")
	upReq, rErr := http.NewRequestWithContext(req.Context(), http.MethodPost, respURL, bytes.NewReader(rawBody))
	if rErr != nil {
		writeOpenAIJSONErr(w, http.StatusBadRequest, rErr.Error())
		return
	}
	r.applyHeaders(upReq.Header)
	upReq.Header.Set("Accept", "text/event-stream")
	resp, doErr := r.client.Do(upReq)
	if doErr != nil {
		// Fail fast (424) on TCP connection failures.
		writeOpenAIJSONErr(w, http.StatusFailedDependency, "connection_failed: "+doErr.Error())
		return
	}
	defer resp.Body.Close()
	noResponsesAPI := resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented
	if resp.StatusCode == http.StatusNotFound {
		errBody := llmwire.ReadBoundedErrorBody(resp.Body)
		if isModelLevelNotFound404(errBody) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(errBody))
			return
		}
		r.failNoResponsesAPI(w, respURL, resp.StatusCode, errBody)
		return
	}
	if noResponsesAPI {
		r.failNoResponsesAPI(w, respURL, resp.StatusCode, llmwire.ReadBoundedErrorBody(resp.Body))
		return
	}
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 16*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			break
		}
	}
}

// failNoResponsesAPI: the address was taken as a Responses endpoint and it answered that it has none. Reported (424:
// retrying cannot help) with how to point the agent at a chat-completions endpoint instead — no silent switch.
func (r *directCodexRelay) failNoResponsesAPI(w http.ResponseWriter, respURL string, status int, body string) {
	msg := fmt.Sprintf("专属直连地址不支持 Responses 接口（%s 回 HTTP %d）；如果它只有 chat 接口，请把地址写成以 /chat/completions 结尾 / "+
		"the direct endpoint has no Responses API (%s answered HTTP %d); for a chat-completions endpoint, end the address with /chat/completions: %s",
		respURL, status, respURL, status, strings.TrimSpace(body))
	if r.onTerminalErr != nil {
		r.onTerminalErr(status, msg)
	}
	writeOpenAIJSONErr(w, http.StatusFailedDependency, msg)
}

type codexResponsesReq struct {
	Model        string            `json:"model"`
	Instructions string            `json:"instructions"`
	Input        json.RawMessage   `json:"input"`
	Tools        []json.RawMessage `json:"tools"`
	Reasoning    *struct {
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

// directRelayTools turns Codex's Responses tools into chat tools the way the gateway does (llmwire): functions as they
// are, namespace members as `ns__name`, freeform tools as `{input}` wrapper functions; tool_search is dropped (every tool
// is sent), web_search is left to Codex's own config (off on non-OpenAI endpoints), any other hosted tool is an error.
// The canonical definitions come back too, for turning the calls back.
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
			// tool_search: chat sends every tool; web_search: Codex is configured without it on non-OpenAI endpoints.
		default:
			return nil, nil, fmt.Errorf("工具 `%s` 在 OpenAI Chat Completions 里没有对应 / tool `%s` has no counterpart in OpenAI Chat Completions", t.Type, t.Type)
		}
	}
	if _, err := llmwire.WireToolNames(defs); err != nil {
		return nil, nil, err
	}
	return chatTools, defs, nil
}

// placeDirectSystemTurns lays out system messages like the gateway does for non-OpenAI chat upstreams
// (llmwire.PlaceSystemTurns): those before the first assistant turn join one leading system message, later ones stay in
// place as user text wrapped in <system-reminder>.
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
		// Coalesce contiguous calls (and attach onto an immediately preceding assistant message) into ONE assistant
		// message with several `tool_calls`.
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
				outVal := ""
				switch v := item["output"].(type) {
				case string:
					outVal = v
				default:
					if raw, err := json.Marshal(v); err == nil {
						outVal = string(raw)
					}
				}
				if strings.TrimSpace(callID) == "" {
					// An output no call is waiting for (heartbeat / injected note): kept as user text.
					msgs = append(msgs, map[string]any{"role": "user", "content": outVal})
					continue
				}
				msgs = append(msgs, map[string]any{
					"role":         "tool",
					"tool_call_id": callID,
					"content":      outVal,
				})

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
	raw, err := json.Marshal(payload)
	return raw, model, defs, err
}

// codexItemText is the text of an item's content (string or parts).
func codexItemText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, part := range c {
			if pm, _ := part.(map[string]any); pm != nil {
				if t, _ := pm["text"].(string); t != "" {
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

func (r *directCodexRelay) translateResponsesViaChatV1(w http.ResponseWriter, ctx context.Context, rawBody []byte) {
	var in codexResponsesReq
	if err := json.Unmarshal(rawBody, &in); err != nil {
		writeOpenAIJSONErr(w, http.StatusBadRequest, err.Error())
		return
	}
	chatURL, _ := llmwire.NormalizeEndpointURL(r.rawBaseURL, "openai-v1")

	var resp *http.Response
	var model string
	var defs []*mgv1.CanonicalToolDefinition
	stripExtras := false
	transientRetries := 0
	for {
		chatBytes, mName, toolDefs, err := buildChatV1FromCodexResponses(in, stripExtras)
		if err != nil {
			writeOpenAIJSONErr(w, http.StatusBadRequest, err.Error())
			return
		}
		model, defs = mName, toolDefs
		upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL, bytes.NewReader(chatBytes))
		if err != nil {
			writeOpenAIJSONErr(w, http.StatusBadRequest, err.Error())
			return
		}
		r.applyHeaders(upReq.Header)
		upReq.Header.Set("Accept", "text/event-stream")
		res, doErr := r.client.Do(upReq)
		if doErr != nil {
			errMsg := "connection_failed: " + doErr.Error()
			if r.onTerminalErr != nil {
				r.onTerminalErr(0, errMsg)
			}
			writeOpenAIJSONErr(w, http.StatusFailedDependency, errMsg)
			return
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			resp = res
			break
		}
		errBody := llmwire.ReadBoundedErrorBody(res.Body)
		_ = res.Body.Close()
		if (res.StatusCode == 400 || res.StatusCode == 422) && !stripExtras {
			stripExtras = true
			continue
		}
		upErr := llmwire.HTTPErrorUpstreamError(res.StatusCode, errBody, 0)
		fullMsg := fmt.Sprintf("%s (%s)", upErr.GetMessage(), chatURL)
		if upErr.GetRetryable() {
			if transientRetries < 2 {
				transientRetries++
				if r.onRetry != nil {
					r.onRetry(transientRetries, 2, res.StatusCode, fullMsg)
				}
				backoff := time.Duration(transientRetries) * 400 * time.Millisecond
				timer := time.NewTimer(backoff)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				continue
			}
			if r.onTerminalErr != nil {
				r.onTerminalErr(res.StatusCode, fullMsg)
			}
			writeOpenAIJSONErr(w, http.StatusFailedDependency, fullMsg)
			return
		}
		if r.onTerminalErr != nil {
			r.onTerminalErr(res.StatusCode, fullMsg)
		}
		writeOpenAIJSONErr(w, res.StatusCode, fullMsg)
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	flusher, _ := w.(http.Flusher)

	respID := "resp_direct"
	writeRespSSE(w, "response.created", map[string]any{
		"type": "response.created",
		"response": map[string]any{
			"id":     respID,
			"object": "response",
			"status": "in_progress",
			"model":  model,
			"output": []any{},
		},
	})
	if flusher != nil {
		flusher.Flush()
	}

	restore := llmwire.ToolRestoreMap(defs)
	// What the body holds decides how it is read (relays mislabel Content-Type both ways).
	body, format, preview, sniffErr := llmwire.SniffResponseBody(resp)
	switch {
	case sniffErr != nil:
		writeRespFailed(w, flusher, respID, "server_error", "reading the upstream response failed / 读上游回复失败: "+sniffErr.Error())
	case format == llmwire.BodyEmpty:
		writeRespFailed(w, flusher, respID, "server_error", "上游返回了空的回复体 / upstream returned an empty body (HTTP 200)")
	case format == llmwire.BodyUnknown:
		writeRespFailed(w, flusher, respID, "server_error", "上游回复既不是 JSON 也不是 SSE / upstream body is neither JSON nor SSE: "+preview)
	case format == llmwire.BodyJSON:
		r.emitResponsesSSEFromChatJSON(w, flusher, body, respID, model, restore)
	default:
		r.emitResponsesSSEFromChatStream(w, flusher, body, respID, model, restore)
	}
}

// chatUsage is a chat completion's usage, as a Responses usage object (input = the whole prompt with cached_tokens
// inside it, both details present: Codex requires cached_tokens / reasoning_tokens once details are there).
type chatUsage struct {
	PromptTokens        uint64 `json:"prompt_tokens"`
	CompletionTokens    uint64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens uint64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens uint64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u *chatUsage) responsesUsage() map[string]any {
	var cached, reasoning uint64
	if u.PromptTokensDetails != nil {
		cached = u.PromptTokensDetails.CachedTokens
	}
	if u.CompletionTokensDetails != nil {
		reasoning = u.CompletionTokensDetails.ReasoningTokens
	}
	_, prompt := llmwire.OpenAIUsage(u.PromptTokens, cached, 0)
	return map[string]any{
		"input_tokens":          prompt,
		"output_tokens":         u.CompletionTokens,
		"total_tokens":          prompt + u.CompletionTokens,
		"input_tokens_details":  map[string]any{"cached_tokens": cached},
		"output_tokens_details": map[string]any{"reasoning_tokens": reasoning},
	}
}

// restoredCallItem is a chat tool call as the Responses item Codex expects: a namespace member gets its namespace and
// name back, a freeform tool's wrapper call becomes a custom_tool_call with the raw input.
func restoredCallItem(restore map[string]llmwire.WireTool, itemID, callID, wireName, args string) map[string]any {
	wt, ok := restore[wireName]
	if ok && wt.Custom {
		input, err := llmwire.UnwrapCustomToolInput(args)
		if err != nil {
			input = args
		}
		item := map[string]any{
			"id":      "ctc_" + strings.TrimPrefix(itemID, "fc_"),
			"type":    "custom_tool_call",
			"status":  "completed",
			"call_id": callID,
			"name":    wt.Name,
			"input":   input,
		}
		if wt.Namespace != "" {
			item["namespace"] = wt.Namespace
		}
		return item
	}
	if strings.TrimSpace(args) == "" {
		args = "{}"
	}
	item := map[string]any{
		"id":        itemID,
		"type":      "function_call",
		"status":    "completed",
		"call_id":   callID,
		"name":      wireName,
		"arguments": args,
	}
	if ok {
		item["name"] = wt.Name
		if wt.Namespace != "" {
			item["namespace"] = wt.Namespace
		}
	}
	return item
}

func (r *directCodexRelay) emitResponsesSSEFromChatJSON(w http.ResponseWriter, flusher http.Flusher, body io.Reader, respID, model string, restore map[string]llmwire.WireTool) {
	raw, err := io.ReadAll(io.LimitReader(body, 32<<20))
	if err != nil {
		writeRespFailed(w, flusher, respID, "server_error", err.Error())
		return
	}
	var parsed struct {
		Error *struct {
			Type    string `json:"type"`
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage chatUsage `json:"usage"`
	}
	if uErr := json.Unmarshal(raw, &parsed); uErr != nil {
		writeRespFailed(w, flusher, respID, "server_error", "上游回复不是合法 JSON / upstream body is not valid JSON: "+uErr.Error())
		return
	}
	if parsed.Error != nil && (parsed.Error.Message != "" || parsed.Error.Type != "") {
		writeRespInBodyFailure(w, flusher, respID, parsed.Error.Type, fmt.Sprint(parsed.Error.Code), parsed.Error.Message)
		return
	}
	var outItems []map[string]any
	outIdx := 0
	if len(parsed.Choices) > 0 {
		msg := parsed.Choices[0].Message
		reasonTxt := msg.ReasoningContent
		if reasonTxt == "" {
			reasonTxt = msg.Reasoning
		}
		if reasonTxt != "" {
			rItem := map[string]any{
				"id":     "rs_1",
				"type":   "reasoning",
				"status": "completed",
				"summary": []map[string]any{{
					"type": "summary_text",
					"text": reasonTxt,
				}},
			}
			writeRespSSE(w, "response.output_item.added", map[string]any{
				"type":         "response.output_item.added",
				"output_index": outIdx,
				"item": map[string]any{
					"id":      "rs_1",
					"type":    "reasoning",
					"status":  "in_progress",
					"summary": []any{},
				},
			})
			writeRespSSE(w, "response.reasoning_summary_text.delta", map[string]any{
				"type":          "response.reasoning_summary_text.delta",
				"item_id":       "rs_1",
				"output_index":  outIdx,
				"summary_index": 0,
				"delta":         reasonTxt,
			})
			writeRespSSE(w, "response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": outIdx,
				"item":         rItem,
			})
			outItems = append(outItems, rItem)
			outIdx++
		}
		if msg.Content != "" {
			item := map[string]any{
				"id":     "msg_1",
				"type":   "message",
				"status": "completed",
				"role":   "assistant",
				"content": []map[string]any{{
					"type":        "output_text",
					"text":        msg.Content,
					"annotations": []any{},
				}},
			}
			writeRespSSE(w, "response.output_item.added", map[string]any{
				"type":         "response.output_item.added",
				"output_index": outIdx,
				"item":         item,
			})
			writeRespSSE(w, "response.output_text.delta", map[string]any{
				"type":          "response.output_text.delta",
				"item_id":       "msg_1",
				"output_index":  outIdx,
				"content_index": 0,
				"delta":         msg.Content,
			})
			writeRespSSE(w, "response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": outIdx,
				"item":         item,
			})
			outItems = append(outItems, item)
			outIdx++
		}
		for i, tc := range msg.ToolCalls {
			cID := tc.ID
			if cID == "" {
				cID = fmt.Sprintf("call_%d", i+1)
			}
			item := restoredCallItem(restore, fmt.Sprintf("fc_%d", i+1), cID, tc.Function.Name, strings.TrimSpace(tc.Function.Arguments))
			writeRespSSE(w, "response.output_item.added", map[string]any{
				"type":         "response.output_item.added",
				"output_index": outIdx,
				"item":         item,
			})
			writeRespSSE(w, "response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": outIdx,
				"item":         item,
			})
			outItems = append(outItems, item)
			outIdx++
		}
	}
	writeRespSSE(w, "response.completed", map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id":     respID,
			"object": "response",
			"status": "completed",
			"model":  model,
			"output": outItems,
			"usage":  parsed.Usage.responsesUsage(),
		},
	})
	if flusher != nil {
		flusher.Flush()
	}
}

func (r *directCodexRelay) emitResponsesSSEFromChatStream(w http.ResponseWriter, flusher http.Flusher, body io.Reader, respID, model string, restore map[string]llmwire.WireTool) {
	type tcState struct {
		outIdx int
		itemID string
		callID string
		name   string
		custom bool
		args   strings.Builder
	}
	reasonOutIdx := -1
	var reasonBuf strings.Builder
	msgOutIdx := -1
	var textBuf strings.Builder
	nextOutIdx := 0
	toolsByIdx := make(map[int]*tcState)
	var toolOrder []*tcState
	sawDone := false
	finishReason := ""
	var usage chatUsage
	var midErr *struct {
		Type    string `json:"type"`
		Code    any    `json:"code"`
		Message string `json:"message"`
	}

	sseErr := llmwire.ReadSSEStream(body, 0, func(_ string, data []byte) error {
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 {
			return nil
		}
		if bytes.Equal(trimmed, []byte("[DONE]")) {
			sawDone = true
			return nil
		}
		var chunk struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *chatUsage `json:"usage"`
			Error *struct {
				Type    string `json:"type"`
				Code    any    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(trimmed, &chunk) != nil {
			return nil
		}
		if chunk.Error != nil && (chunk.Error.Message != "" || chunk.Error.Type != "") {
			midErr = chunk.Error
			return nil
		}
		if chunk.Usage != nil {
			usage = *chunk.Usage
		}
		if len(chunk.Choices) == 0 {
			return nil
		}
		c0 := chunk.Choices[0]
		if c0.FinishReason != "" {
			finishReason = c0.FinishReason
		}

		thinkDelta := c0.Delta.ReasoningContent
		if thinkDelta == "" {
			thinkDelta = c0.Delta.Reasoning
		}
		if thinkDelta != "" {
			if reasonOutIdx < 0 {
				reasonOutIdx = nextOutIdx
				nextOutIdx++
				writeRespSSE(w, "response.output_item.added", map[string]any{
					"type":         "response.output_item.added",
					"output_index": reasonOutIdx,
					"item": map[string]any{
						"id":      "rs_1",
						"type":    "reasoning",
						"status":  "in_progress",
						"summary": []any{},
					},
				})
			}
			reasonBuf.WriteString(thinkDelta)
			writeRespSSE(w, "response.reasoning_summary_text.delta", map[string]any{
				"type":          "response.reasoning_summary_text.delta",
				"item_id":       "rs_1",
				"output_index":  reasonOutIdx,
				"summary_index": 0,
				"delta":         thinkDelta,
			})
			if flusher != nil {
				flusher.Flush()
			}
		}

		if c0.Delta.Content != "" {
			if msgOutIdx < 0 {
				msgOutIdx = nextOutIdx
				nextOutIdx++
				writeRespSSE(w, "response.output_item.added", map[string]any{
					"type":         "response.output_item.added",
					"output_index": msgOutIdx,
					"item": map[string]any{
						"id":      "msg_1",
						"type":    "message",
						"status":  "in_progress",
						"role":    "assistant",
						"content": []any{},
					},
				})
			}
			textBuf.WriteString(c0.Delta.Content)
			writeRespSSE(w, "response.output_text.delta", map[string]any{
				"type":          "response.output_text.delta",
				"item_id":       "msg_1",
				"output_index":  msgOutIdx,
				"content_index": 0,
				"delta":         c0.Delta.Content,
			})
			if flusher != nil {
				flusher.Flush()
			}
		}

		for _, tc := range c0.Delta.ToolCalls {
			st := toolsByIdx[tc.Index]
			if st == nil || (tc.ID != "" && st.callID != "" && st.callID != tc.ID) {
				cID := tc.ID
				if cID == "" {
					cID = fmt.Sprintf("call_%d", nextOutIdx+1)
				}
				itemID := fmt.Sprintf("fc_%d", nextOutIdx+1)
				st = &tcState{
					outIdx: nextOutIdx,
					itemID: itemID,
					callID: cID,
					name:   tc.Function.Name,
					custom: restore[tc.Function.Name].Custom,
				}
				nextOutIdx++
				toolsByIdx[tc.Index] = st
				toolOrder = append(toolOrder, st)
				added := restoredCallItem(restore, st.itemID, st.callID, st.name, "")
				added["status"] = "in_progress"
				if st.custom {
					added["input"] = ""
				} else {
					added["arguments"] = ""
				}
				writeRespSSE(w, "response.output_item.added", map[string]any{
					"type":         "response.output_item.added",
					"output_index": st.outIdx,
					"item":         added,
				})
			} else {
				if tc.ID != "" && st.callID == "" {
					st.callID = tc.ID
				}
				if tc.Function.Name != "" && st.name == "" {
					st.name = tc.Function.Name
					st.custom = restore[st.name].Custom
				}
			}
			if tc.Function.Arguments != "" {
				st.args.WriteString(tc.Function.Arguments)
				if !st.custom {
					// A freeform call's input is only known once its wrapper arguments are complete.
					writeRespSSE(w, "response.function_call_arguments.delta", map[string]any{
						"type":         "response.function_call_arguments.delta",
						"item_id":      st.itemID,
						"output_index": st.outIdx,
						"delta":        tc.Function.Arguments,
					})
				}
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		return nil
	})

	if midErr != nil {
		writeRespInBodyFailure(w, flusher, respID, midErr.Type, fmt.Sprint(midErr.Code), midErr.Message)
		return
	}
	if sseErr != nil || (!sawDone && finishReason == "") {
		msg := "stream_truncated: upstream closed SSE stream before [DONE]"
		if sseErr != nil {
			msg = "stream_interrupted: " + sseErr.Error()
		}
		writeRespFailed(w, flusher, respID, "server_error", msg)
		return
	}

	var outItems []map[string]any
	if reasonOutIdx >= 0 {
		doneReason := map[string]any{
			"id":     "rs_1",
			"type":   "reasoning",
			"status": "completed",
			"summary": []map[string]any{{
				"type": "summary_text",
				"text": reasonBuf.String(),
			}},
		}
		writeRespSSE(w, "response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": reasonOutIdx,
			"item":         doneReason,
		})
		outItems = append(outItems, doneReason)
	}
	if msgOutIdx >= 0 {
		doneMsg := map[string]any{
			"id":     "msg_1",
			"type":   "message",
			"status": "completed",
			"role":   "assistant",
			"content": []map[string]any{{
				"type":        "output_text",
				"text":        textBuf.String(),
				"annotations": []any{},
			}},
		}
		writeRespSSE(w, "response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": msgOutIdx,
			"item":         doneMsg,
		})
		outItems = append(outItems, doneMsg)
	}
	for _, st := range toolOrder {
		doneItem := restoredCallItem(restore, st.itemID, st.callID, st.name, strings.TrimSpace(st.args.String()))
		if doneItem["type"] == "custom_tool_call" {
			writeRespSSE(w, "response.custom_tool_call_input.delta", map[string]any{
				"type":         "response.custom_tool_call_input.delta",
				"item_id":      doneItem["id"],
				"output_index": st.outIdx,
				"delta":        doneItem["input"],
			})
		}
		writeRespSSE(w, "response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": st.outIdx,
			"item":         doneItem,
		})
		outItems = append(outItems, doneItem)
	}
	writeRespSSE(w, "response.completed", map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id":     respID,
			"object": "response",
			"status": "completed",
			"model":  model,
			"output": outItems,
			"usage":  usage.responsesUsage(),
		},
	})
	if flusher != nil {
		flusher.Flush()
	}
}

func writeRespSSE(w http.ResponseWriter, event string, data any) {
	raw, _ := json.Marshal(data)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, string(raw))
}

// writeRespInBodyFailure reports an error the upstream put in the body of its 200: classified by its type / code (so
// Codex tells fatal, compact and retry apart) and said to come from the body.
func writeRespInBodyFailure(w http.ResponseWriter, flusher http.Flusher, respID, errType, errCode, message string) {
	if errCode == "<nil>" {
		errCode = ""
	}
	upErr := llmwire.InBodyUpstreamError(errType, errCode, message, false)
	class := llmwire.ClassifyUpstreamFailure(llmwire.FailureFromDialectError(upErr, false))
	writeRespFailed(w, flusher, respID, class.Info().OpenAICode, upErr.GetMessage())
}

func writeRespFailed(w http.ResponseWriter, flusher http.Flusher, respID, code, msg string) {
	writeRespSSE(w, "response.failed", map[string]any{
		"type": "response.failed",
		"response": map[string]any{
			"id":     respID,
			"object": "response",
			"status": "failed",
			"error": map[string]any{
				"code":    code,
				"message": msg,
			},
		},
	})
	if flusher != nil {
		flusher.Flush()
	}
}

func writeOpenAIJSONErr(w http.ResponseWriter, status int, msg string) {
	if status < 400 {
		status = http.StatusBadGateway
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "upstream_error",
		},
	})
}
