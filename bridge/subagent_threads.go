package bridge

import (
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// Codex sub-agents (multi_agent_v1: spawn_agent / send_input / wait_agent / close_agent / resume_agent) run as threads
// of their own inside the same app-server. Their notifications carry the sub-agent's threadId, which is no ACP
// session: before, everything they did was dropped. A spawn's collabAgentToolCall (item/completed, tool spawnAgent)
// names the new thread in receiverThreadIds — always before that thread's first event — so the bridge records
// sub-agent thread → the caller's session + the spawn call, and:
//   - its messages, thoughts and tool calls go out on the caller's session tagged _meta.parentToolCallId (the host
//     mirrors them into a read-only child conversation, as for Claude Code's Agent);
//   - its turn ending ends the mirror (MetaSubagentEnded); send_input waking it again reopens the mirror on the host;
//   - its approvals, questions and Vantaloom tool calls are the caller's session's (mode, tools, the user's answers);
//   - nothing of the caller's own turn state is touched (a sub-agent's turn/completed is not the caller's).
// A sub-agent's own sub-agents fold into the same mirror (the host mirrors one level).

type subagentThread struct {
	rootThread string // the caller's thread = its ACP session id
	spawnCall  string // the spawnAgent item in the caller's flow
	title      string // its task's first line (names it in the caller's wait / send_input rows)
	sawDelta   bool   // the current agentMessage arrived as deltas (its item/completed text is a repeat)
}

// noteSpawnedAgents records the threads a spawnAgent call created.
func (b *Bridge) noteSpawnedAgents(senderThread, callID string, item map[string]any) {
	if tool, _ := item["tool"].(string); tool != "spawnAgent" || strings.TrimSpace(callID) == "" {
		return
	}
	receivers, _ := item["receiverThreadIds"].([]any)
	if len(receivers) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	root, call := senderThread, callID
	if parent := b.subagents[senderThread]; parent != nil {
		root, call = parent.rootThread, parent.spawnCall
	}
	if b.subagents == nil {
		b.subagents = make(map[string]*subagentThread)
	}
	title := taskTitle(item)
	for _, r := range receivers {
		if id, _ := r.(string); strings.TrimSpace(id) != "" {
			b.subagents[id] = &subagentThread{rootThread: root, spawnCall: call, title: title}
		}
	}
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

// endSubagentTurn: a sub-agent's turn finished — its mirror ends (completed / failed / killed when interrupted).
func (b *Bridge) endSubagentTurn(threadID, status string) bool {
	if b.subagentOf(threadID) == nil {
		return false
	}
	how := "completed"
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed":
		how = "failed"
	case "interrupted":
		how = "killed"
	}
	b.emitACPUpdate(threadID, map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"_meta":         map[string]any{acp.MetaSubagentEnded: how},
	})
	return true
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
