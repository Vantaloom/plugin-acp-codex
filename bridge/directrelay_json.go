package bridge

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	mgv1 "vantaloom.dev/proto/gen/vantaloom/plugins/model_gateway/v1"
	"vantaloom.dev/sdk/go/llmwire"
)

func (r *directCodexRelay) translateResponsesViaChatV1(w http.ResponseWriter, req *http.Request, rawBody []byte) {
	var in codexResponsesReq
	if err := json.Unmarshal(rawBody, &in); err != nil {
		writeOpenAIJSONErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.PreviousResponseID != nil || len(in.Conversation) > 0 && string(in.Conversation) != "null" {
		writeOpenAIJSONErr(w, http.StatusBadRequest, "Chat Completions requires full input history; previous_response_id and conversation are not supported")
		return
	}
	ctx := req.Context()
	source := llmwire.CaptureRelaySource(req)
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
		upReq, err := source.Request(ctx, http.MethodPost, chatURL, chatBytes, true)
		if err != nil {
			writeOpenAIJSONErr(w, http.StatusBadRequest, err.Error())
			return
		}
		upReq.Header.Set("Content-Type", "application/json")
		upReq.Header.Set("Accept", "text/event-stream, application/json")
		r.applyHeaders(upReq.Header)
		res, doErr := r.client.Do(upReq)
		if doErr != nil {
			errMsg := "connection_failed: " + doErr.Error()
			if r.onTerminalErr != nil {
				r.onTerminalErr(0, errMsg)
			}
			writeOpenAIJSONErr(w, http.StatusFailedDependency, errMsg)
			return
		}
		if res.StatusCode == http.StatusNoContent || res.StatusCode == http.StatusResetContent {
			defer res.Body.Close()
			llmwire.RelayResponse(w, res, nil)
			return
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			resp = res
			break
		}
		errBody := string(llmwire.InspectRelayRejection(res))
		if (res.StatusCode == 400 || res.StatusCode == 422) && !stripExtras &&
			llmwire.IsUnsupportedChatOption(errBody) {
			res.Body.Close()
			stripExtras = true
			continue
		}
		upErr := llmwire.HTTPErrorUpstreamError(res.StatusCode, errBody, 0)
		fullMsg := upErr.GetMessage()
		if upErr.GetRetryable() && transientRetries < 2 {
			res.Body.Close()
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
		defer res.Body.Close()
		llmwire.RelayResponse(w, res, nil)
		return
	}
	defer resp.Body.Close()
	decoded, err := llmwire.OpenRelayResponseBody(resp)
	if err != nil {
		writeOpenAIJSONErr(w, http.StatusBadGateway, err.Error())
		return
	}
	defer decoded.Close()
	w, finish := llmwire.TranslatedResponse(w, resp)
	defer finish()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-store")
	}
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
	body, format, preview, sniffErr := llmwire.SniffBody(decoded)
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
