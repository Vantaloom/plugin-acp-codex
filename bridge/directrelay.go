package bridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"

	"vantaloom.dev/sdk/go/llmwire"
)

// directCodexRelay provides an in-process loopback (`127.0.0.1:0/v1`) adapter for `Codex` Dedicated Direct (`DirectTrack`).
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

func (r *directCodexRelay) failNoResponsesAPI(w http.ResponseWriter, respURL string, status int, body string) {
	msg := fmt.Sprintf("专属直连地址不支持 Responses 接口（%s 回 HTTP %d）；如果它只有 chat 接口，请把地址写成以 /chat/completions 结尾 / "+
		"the direct endpoint has no Responses API (%s answered HTTP %d); for a chat-completions endpoint, end the address with /chat/completions: %s",
		respURL, status, respURL, status, strings.TrimSpace(body))
	if r.onTerminalErr != nil {
		r.onTerminalErr(status, msg)
	}
	writeOpenAIJSONErr(w, http.StatusFailedDependency, msg)
}
