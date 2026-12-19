package bridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"vantaloom.dev/sdk/go/llmwire"
)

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
