package bridge

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// Vantaloom's tools as an MCP server of the thread, for the tracks where Codex keeps its own tools. Codex hands a
// thread's dynamicTools to that thread only: its own sub-agents never see them. The servers of `mcp_servers` they
// inherit, so there the bridge serves the tools itself, on a loopback port only this Codex process has the token of,
// and passes every call on to the host as it does for a dynamic tool. Codex says in the call's _meta which thread and
// which item it is; whichever of the call and its item/started comes first opens the row in the flow.

const (
	mountedServerName = "vantaloom"
	// Codex gives up on an MCP call after 60 seconds by default. A call may wait for the user's approval or run a long
	// command; what ends it is the host, or the user stopping the turn.
	mountedToolTimeoutSec = 7 * 24 * 3600
	mountedCallMaxBytes   = 32 << 20
	mcpSessionHeader      = "Mcp-Session-Id"
)

type toolMount struct {
	tools map[string]bridgedMCPTool // by the name Codex calls it
	specs []map[string]any          // tools/list

	mu       sync.Mutex
	inFlight map[string]context.CancelFunc // by MCP session and request id
}

// mountedCall is one call of a mounted tool, from its first sign to its item/completed.
type mountedCall struct {
	reported bool // its result is in the flow
}

// mountTools serves tools to the thread about to start; the returned value is its `mcp_servers` entry.
func (b *Bridge) mountTools(tools map[string]bridgedMCPTool, dynamicSpecs []map[string]any) (map[string]any, error) {
	specs := make([]map[string]any, 0, len(dynamicSpecs))
	for _, ds := range dynamicSpecs {
		specs = append(specs, map[string]any{"name": ds["name"], "description": ds["description"], "inputSchema": ds["inputSchema"]})
	}
	token := make([]byte, 24)
	if _, err := rand.Read(token); err != nil {
		return nil, err
	}
	b.mountMu.Lock()
	defer b.mountMu.Unlock()
	if b.mountServer == nil {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		b.mountURL = "http://" + ln.Addr().String() + "/mcp"
		b.mountServer = &http.Server{Handler: http.HandlerFunc(b.serveMount), ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = b.mountServer.Serve(ln) }()
	}
	if b.mounts == nil {
		b.mounts = map[string]*toolMount{}
	}
	secret := hex.EncodeToString(token)
	b.mounts[secret] = &toolMount{tools: tools, specs: specs}
	return map[string]any{
		"url":                          b.mountURL,
		"http_headers":                 map[string]string{"Authorization": "Bearer " + secret},
		"required":                     true,
		"default_tools_approval_mode":  "approve", // the host decides, inside the call
		"supports_parallel_tool_calls": true,
		"tool_timeout_sec":             mountedToolTimeoutSec,
	}, nil
}

func (b *Bridge) closeMount() {
	b.mountMu.Lock()
	defer b.mountMu.Unlock()
	if b.mountServer != nil {
		_ = b.mountServer.Close()
	}
}

func (b *Bridge) mountFor(r *http.Request) *toolMount {
	secret, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	b.mountMu.Lock()
	defer b.mountMu.Unlock()
	for token, m := range b.mounts {
		if subtle.ConstantTimeCompare([]byte(token), []byte(secret)) == 1 {
			return m
		}
	}
	return nil
}

func (b *Bridge) serveMount(w http.ResponseWriter, r *http.Request) {
	m := b.mountFor(r)
	if m == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "only POST", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, mountedCallMaxBytes)).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	client := r.Header.Get(mcpSessionHeader) // Codex and each of its sub-agents connect on their own
	if len(req.ID) == 0 {
		if req.Method == "notifications/cancelled" {
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			m.cancel(client + "/" + string(p.RequestID))
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	var rpcErr *acp.RPCError
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		w.Header().Set(mcpSessionHeader, rand.Text())
		result = map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": mountedServerName, "version": "1"},
		}
	case "ping":
		result = map[string]any{}
	case "tools/list":
		result = map[string]any{"tools": m.specs}
	case "tools/call":
		ctx, done := m.track(r.Context(), client+"/"+string(req.ID))
		result = b.callMountedTool(ctx, m, req.Params)
		done()
	default:
		rpcErr = &acp.RPCError{Code: acp.CodeMethodNotFound, Message: "method not found: " + req.Method}
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if rpcErr != nil {
		reply["error"] = rpcErr
	} else {
		reply["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reply)
}

func (m *toolMount) track(parent context.Context, key string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	m.mu.Lock()
	if m.inFlight == nil {
		m.inFlight = map[string]context.CancelFunc{}
	}
	m.inFlight[key] = cancel
	m.mu.Unlock()
	return ctx, func() {
		cancel()
		m.mu.Lock()
		delete(m.inFlight, key)
		m.mu.Unlock()
	}
}

func (m *toolMount) cancel(key string) {
	m.mu.Lock()
	cancel := m.inFlight[key]
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (b *Bridge) callMountedTool(ctx context.Context, m *toolMount, raw json.RawMessage) map[string]any {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      struct {
			CallID   string `json:"callId"`
			ThreadID string `json:"threadId"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return failedTool("invalid call: " + err.Error()).mcpResult()
	}
	bt, ok := m.tools[p.Name]
	if !ok {
		return failedTool("no such tool: " + p.Name).mcpResult()
	}
	sess := b.awaitThread(ctx, p.Meta.ThreadID)
	if sess == nil || p.Meta.CallID == "" {
		fmt.Fprintf(os.Stderr, "[codex] a call of %s from a thread the bridge does not know: thread %q, call %q\n", p.Name, p.Meta.ThreadID, p.Meta.CallID)
		return failedTool("Vantaloom does not know the Codex thread this call came from").mcpResult()
	}
	args := argumentsOrEmpty(p.Arguments)
	b.openMountedRow(p.Meta.ThreadID, p.Meta.CallID, bt, args)
	done := b.waiting(p.Meta.ThreadID, p.Meta.CallID)
	out := b.runTool(ctx, sess.threadID, p.Meta.CallID, bt, args)
	done()
	if ctx.Err() != nil {
		out = failedTool("这次调用被停止了")
	}
	if b.markMountedReported(p.Meta.CallID) {
		b.emitACPUpdate(p.Meta.ThreadID, out.rowUpdate(p.Meta.CallID, bt.Spec.Name))
	}
	return out.mcpResult()
}

// awaitThread is the session a thread runs under. A sub-agent's first call can overtake, on its own connection, the
// notification that names its thread.
func (b *Bridge) awaitThread(ctx context.Context, threadID string) *bridgedSession {
	deadline := time.Now().Add(2 * time.Second)
	for {
		if sess := b.sessionForThread(threadID); sess != nil || threadID == "" || time.Now().After(deadline) || ctx.Err() != nil {
			return sess
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func argumentsOrEmpty(raw json.RawMessage) string {
	if s := strings.TrimSpace(string(raw)); s != "" && s != "null" {
		return s
	}
	return "{}"
}

// mountedTool is the tool of an mcpToolCall item when the bridge serves it.
func (b *Bridge) mountedTool(threadID string, item map[string]any) (bridgedMCPTool, bool) {
	server, _ := item["server"].(string)
	name, _ := item["tool"].(string)
	sess := b.sessionForThread(threadID)
	if sess == nil || !sess.toolsMounted || server != mountedServerName {
		return bridgedMCPTool{}, false
	}
	bt, ok := sess.tools[name]
	return bt, ok
}

func (b *Bridge) openMountedRow(threadID, callID string, bt bridgedMCPTool, args string) {
	b.mountMu.Lock()
	_, open := b.mountedCalls[callID]
	if !open {
		if b.mountedCalls == nil {
			b.mountedCalls = map[string]*mountedCall{}
		}
		b.mountedCalls[callID] = &mountedCall{}
	}
	b.mountMu.Unlock()
	if !open {
		b.emitACPUpdate(threadID, toolRow(callID, bt, args))
	}
}

// markMountedReported: the caller puts the call's result into the flow (false: the call is over there already).
func (b *Bridge) markMountedReported(callID string) bool {
	b.mountMu.Lock()
	defer b.mountMu.Unlock()
	c := b.mountedCalls[callID]
	if c == nil || c.reported {
		return false
	}
	c.reported = true
	return true
}

// closeMountedRow ends a call at its item/completed. Without a result of ours Codex ended it itself: it refused the
// call, or the turn was stopped.
func (b *Bridge) closeMountedRow(threadID, callID string, bt bridgedMCPTool, item map[string]any) {
	unreported := b.markMountedReported(callID)
	b.mountMu.Lock()
	delete(b.mountedCalls, callID)
	b.mountMu.Unlock()
	if !unreported {
		return
	}
	reason := "Codex 没有执行完这次调用"
	if e, _ := item["error"].(map[string]any); e != nil {
		if msg, _ := e["message"].(string); msg != "" {
			reason = msg
		}
	}
	b.emitACPUpdate(threadID, failedTool(reason).rowUpdate(callID, bt.Spec.Name))
}

func toolRow(callID string, bt bridgedMCPTool, args string) map[string]any {
	return map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    callID,
		"title":         bt.Spec.Name,
		"kind":          bt.ACPKind,
		"status":        "in_progress",
		"rawInput":      json.RawMessage(args),
		"_meta":         map[string]any{"toolName": bt.Spec.Name},
	}
}
