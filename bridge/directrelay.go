package bridge

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"

	"vantaloom.dev/sdk/go/llmwire"
)

// Only an explicit Chat Completions URL needs the loopback Responses translator.
type directCodexRelay struct {
	rawBaseURL    string
	apiKey        string
	headers       map[string]string
	client        *http.Client
	ln            net.Listener
	srv           *http.Server
	onRetry       func(attempt, maxRetries, httpStatus int, msg string)
	onTerminalErr func(httpStatus int, msg string)
}

func isChatCompletionsAddress(rawBaseURL string) bool {
	low := strings.ToLower(strings.TrimRight(strings.TrimSuffix(strings.TrimSpace(rawBaseURL), "#"), "/"))
	return strings.HasSuffix(low, "/chat/completions") || strings.HasSuffix(low, "/chat/completion")
}

func startDirectCodexRelay(rawBaseURL, apiKey, headersJSON string) (*directCodexRelay, error) {
	trimmed := strings.TrimSpace(rawBaseURL)
	if !isChatCompletionsAddress(trimmed) {
		return nil, errors.New("Codex translation requires a Chat Completions endpoint")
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
	r.translateResponsesViaChatV1(w, req.Context(), rawBody)
}
