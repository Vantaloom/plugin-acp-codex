package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// Codex sub-agents run as threads of their own inside the same app-server. Their notifications carry the sub-agent's
// threadId, which is no ACP session. The caller's thread names each new one before its first event: multi_agent_v1
// (any model Codex does not know) in the receiverThreadIds of the spawn's collabAgentToolCall, v2 (Codex's newer models)
// in a subAgentActivity item. The bridge records sub-agent thread → the caller's session + the spawn call, and:
//   - its messages, thoughts and tool calls go out on the caller's session tagged _meta.parentToolCallId (the host
//     mirrors them into a read-only child conversation, as for Claude Code's Agent);
//   - its turn ending ends the mirror (MetaSubagentEnded), after what went wrong if it failed; send_input waking it
//     again reopens the mirror on the host;
//   - stopping the caller's turn stops it: Codex by itself lets it run on;
//   - its approvals, questions and Vantaloom tool calls are the caller's session's (mode, tools, the user's answers);
//   - nothing of the caller's own turn state is touched (a sub-agent's turn/completed is not the caller's).
// A sub-agent's own sub-agents fold into the same mirror (the host mirrors one level).

type subagentThread struct {
	rootThread string                      // the caller's thread = its ACP session id
	spawnCall  string                      // the spawnAgent item in the caller's flow
	model      string                      // the model it was started on ("" not said)
	title      string                      // its task's first line (names it in the caller's wait / send_input rows)
	sawDelta   bool                        // the current agentMessage arrived as deltas (its item/completed text is a repeat)
	turnID     string                      // the turn it is running ("" when idle)
	lastErr    string                      // the last error of that turn
	retries    int                         // how often Codex retried its request in that turn
	outputs    map[string]*strings.Builder // what its running commands printed, by item
}

// noteSpawnedAgents records the threads a spawnAgent call created.
func (b *Bridge) noteSpawnedAgents(senderThread, callID string, item map[string]any) {
	if tool, _ := item["tool"].(string); tool != "spawnAgent" || strings.TrimSpace(callID) == "" {
		return
	}
	receivers, _ := item["receiverThreadIds"].([]any)
	for _, r := range receivers {
		if id, _ := r.(string); strings.TrimSpace(id) != "" {
			model, _ := item["model"].(string)
			b.addSubagent(senderThread, callID, id, taskTitle(item), model)
		}
	}
}

// addSubagent records a sub-agent's thread; false when it was known.
func (b *Bridge) addSubagent(senderThread, callID, threadID, title, model string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.subagents[threadID] != nil {
		return false
	}
	root, call := senderThread, callID
	if parent := b.subagents[senderThread]; parent != nil {
		root, call = parent.rootThread, parent.spawnCall
	}
	if b.subagents == nil {
		b.subagents = make(map[string]*subagentThread)
	}
	b.subagents[threadID] = &subagentThread{rootThread: root, spawnCall: call, title: title, model: model}
	return true
}

// onSubagentActivity takes multi-agent v2's only trace in the caller's thread: a sub-agent was started, spoken to or
// interrupted (how it ends, its own turn says). The task itself is not in it, only the name the caller gave it.
func (b *Bridge) onSubagentActivity(senderThread, itemID string, item map[string]any) {
	kind, _ := item["kind"].(string)
	child, _ := item["agentThreadId"].(string)
	path, _ := item["agentPath"].(string)
	if child == "" || itemID == "" {
		return
	}
	title := path[strings.LastIndex(path, "/")+1:]
	tool := ""
	switch kind {
	case "started":
		model, _ := item["model"].(string)
		if !b.addSubagent(senderThread, itemID, child, title, model) {
			return // its item/started was here already
		}
		tool = "spawn_agent"
	case "interacted":
		tool = "send_message"
	case "interrupted":
		tool = "interrupt_agent"
	default:
		return
	}
	in := map[string]any{"description": title}
	for _, k := range []string{"model", "reasoningEffort"} {
		if v, _ := item[k].(string); v != "" {
			in[k] = v
		}
	}
	rawIn, _ := json.Marshal(in)
	b.emitACPUpdate(senderThread, map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    itemID,
		"title":         title,
		"kind":          "think",
		"status":        "completed",
		"rawInput":      json.RawMessage(rawIn),
		"_meta":         map[string]any{"toolName": tool},
	})
}

func (b *Bridge) subagentOf(threadID string) *subagentThread {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.subagents[strings.TrimSpace(threadID)]
}

// acpSessionFor is the ACP session a thread's requests belong to: its own, or the caller's for a sub-agent.
func (b *Bridge) acpSessionFor(threadID string) string {
	if sa := b.subagentOf(threadID); sa != nil {
		return sa.rootThread
	}
	return threadID
}

// sessionForThread is the bridged session whose settings (mode, Vantaloom tools) a thread runs under.
func (b *Bridge) sessionForThread(threadID string) *bridgedSession {
	if sess := b.lookupSession(threadID); sess != nil {
		return sess
	}
	if sa := b.subagentOf(threadID); sa != nil {
		return b.lookupSession(sa.rootThread)
	}
	return nil
}

// routeUpdate rewrites a sub-agent thread's update onto the caller's session; ok=false: not a sub-agent thread.
func (b *Bridge) routeUpdate(threadID string, update map[string]any) (string, map[string]any, bool) {
	sa := b.subagentOf(threadID)
	if sa == nil {
		return threadID, update, false
	}
	meta, _ := update["_meta"].(map[string]any)
	merged := make(map[string]any, len(meta)+1)
	for k, v := range meta {
		merged[k] = v
	}
	merged[acp.MetaParentToolCallID] = sa.spawnCall
	out := make(map[string]any, len(update))
	for k, v := range update {
		out[k] = v
	}
	out["_meta"] = merged
	return sa.rootThread, out, true
}

// markSubagentDelta / takeSubagentDelta track a sub-agent's streamed message, as activeTurn.sawMsgDelta does for a
// session: ok=false when the thread is no sub-agent.
func (b *Bridge) markSubagentDelta(threadID string, saw bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	sa := b.subagents[strings.TrimSpace(threadID)]
	if sa == nil {
		return false
	}
	sa.sawDelta = saw
	return true
}

func (b *Bridge) takeSubagentDelta(threadID string) (saw, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	sa := b.subagents[strings.TrimSpace(threadID)]
	if sa == nil {
		return false, false
	}
	saw, sa.sawDelta = sa.sawDelta, false
	return saw, true
}

// beginSubagentTurn: a sub-agent started working.
func (b *Bridge) beginSubagentTurn(threadID, turnID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if sa := b.subagents[threadID]; sa != nil {
		sa.turnID, sa.lastErr, sa.retries, sa.outputs = turnID, "", 0, nil
	}
}

// subagentOutput adds to what a sub-agent's command printed and returns all of it.
func (b *Bridge) subagentOutput(threadID, itemID, delta string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	sa := b.subagents[threadID]
	if sa == nil {
		return ""
	}
	if sa.outputs == nil {
		sa.outputs = map[string]*strings.Builder{}
	}
	if sa.outputs[itemID] == nil {
		sa.outputs[itemID] = &strings.Builder{}
	}
	sa.outputs[itemID].WriteString(delta)
	return sa.outputs[itemID].String()
}

// noteSubagentError keeps an error of a sub-agent's request; when Codex tries again it returns which attempt that is.
func (b *Bridge) noteSubagentError(threadID, msg string, willRetry bool) (attempt int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	sa := b.subagents[threadID]
	if sa == nil {
		return 0
	}
	if msg != "" {
		sa.lastErr = msg
	}
	if !willRetry {
		return 0
	}
	sa.retries++
	return sa.retries
}

// endSubagentTurn: a sub-agent's turn finished — its mirror ends (completed / failed / killed when interrupted).
func (b *Bridge) endSubagentTurn(threadID, status, errMsg string) bool {
	b.mu.Lock()
	sa := b.subagents[strings.TrimSpace(threadID)]
	if sa == nil {
		b.mu.Unlock()
		return false
	}
	if len(sa.lastErr) > len(errMsg) {
		errMsg = sa.lastErr
	}
	sa.turnID, sa.outputs = "", nil
	b.mu.Unlock()
	how := "completed"
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed":
		how = "failed"
		if errMsg == "" {
			errMsg = "Codex 没有说明原因"
		}
		b.emitACPUpdate(threadID, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       acp.TextBlock("\n\n出错了：" + errMsg),
		})
	case "interrupted":
		how = "killed"
	}
	b.emitACPUpdate(threadID, map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"_meta":         map[string]any{acp.MetaSubagentEnded: how},
	})
	return true
}

// interruptSubagents stops the sub-agents working for a session.
func (b *Bridge) interruptSubagents(rootThread string) {
	running := map[string]string{}
	b.mu.RLock()
	for id, sa := range b.subagents {
		if sa.rootThread == rootThread && sa.turnID != "" {
			running[id] = sa.turnID
		}
	}
	b.mu.RUnlock()
	var wg sync.WaitGroup
	for thread, turn := range running {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := b.codexPeer.Call(ctx, "turn/interrupt", map[string]any{"threadId": thread, "turnId": turn}, nil); err != nil {
				fmt.Fprintf(os.Stderr, "[codex] stopping sub-agent %s failed: %v\n", thread, err)
			}
		})
	}
	wg.Wait()
}

// collabCallTitle names a multi-agent call in the flow: a spawn by its task's first line (as Claude Code's Agent row
// shows its description); a call on existing sub-agents (wait, send_input, close…) by theirs; otherwise the tool.
func (b *Bridge) collabCallTitle(tool string, item map[string]any) string {
	if tool == "spawnAgent" {
		if t := taskTitle(item); t != "" {
			return t
		}
		return tool
	}
	receivers, _ := item["receiverThreadIds"].([]any)
	var names []string
	for _, r := range receivers {
		id, _ := r.(string)
		if sa := b.subagentOf(id); sa != nil && sa.title != "" {
			names = append(names, sa.title)
		}
	}
	if len(names) > 0 {
		return strings.Join(names, "、")
	}
	return tool
}

// subagentReports is what a multi-agent call brought back: the last message of each sub-agent it was about ("" while
// they have none yet).
func (b *Bridge) subagentReports(item map[string]any) string {
	states, _ := item["agentsStates"].(map[string]any)
	receivers, _ := item["receiverThreadIds"].([]any)
	var reports []string
	for _, r := range receivers {
		id, _ := r.(string)
		state, _ := states[id].(map[string]any)
		text, _ := state["message"].(string)
		if text = strings.TrimSpace(text); text == "" {
			continue
		}
		if sa := b.subagentOf(id); len(receivers) > 1 && sa != nil && sa.title != "" {
			text = sa.title + "：\n" + text
		}
		reports = append(reports, text)
	}
	return strings.Join(reports, "\n\n")
}

// taskTitle is the first line of a spawn's task ("" without one).
func taskTitle(item map[string]any) string {
	prompt, _ := item["prompt"].(string)
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(prompt), "\n", 2)[0])
	if r := []rune(line); len(r) > 60 {
		line = string(r[:60]) + "…"
	}
	return line
}

// codexCollabToolName is the tool name a multi-agent call is reported under: Codex's own name, except its bare `wait`
// (too generic to recognise) as wait_agent, the multi_agent_v1 function it is.
func codexCollabToolName(tool string) string {
	switch strings.TrimSpace(tool) {
	case "":
		return "multi_agent_v1"
	case "wait":
		return "wait_agent"
	}
	return tool
}
