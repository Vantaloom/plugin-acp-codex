package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

func (b *Bridge) registerACPTurnAndLifecycleHandlers() {
	// Real `session/resume` & `session/load` implementation backed by `codex app-server` `thread/resume`
	resumeOrLoad := func(ctx context.Context, raw json.RawMessage) (any, error) {
		if err := b.ensureCodexAppServer(ctx); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: err.Error()}
		}
		var p acp.SessionResumeParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sid := strings.TrimSpace(p.SessionID)
		if sid == "" {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId is required"}
		}

		toolMap, dynamicSpecs, discErr := b.discoverDynamicTools(ctx, p.McpServers)
		if discErr != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "discover dynamic MCP tools failed: " + discErr.Error()}
		}

		if existing := b.lookupSession(sid); existing != nil {
			existing.mu.Lock()
			if len(toolMap) > 0 || len(p.McpServers) > 0 {
				existing.tools = toolMap
			}
			if strings.TrimSpace(p.Cwd) != "" {
				existing.cwd = strings.TrimSpace(p.Cwd)
			}
			curModel := existing.modelID
			existing.mu.Unlock()
			return acp.SessionNewResult{
				SessionID:     sid,
				ConfigOptions: b.fetchCodexModelConfigOptions(ctx, curModel),
			}, nil
		}

		resumeParams := map[string]any{
			"threadId": sid,
		}
		if strings.TrimSpace(p.Cwd) != "" {
			resumeParams["cwd"] = strings.TrimSpace(p.Cwd)
		}
		if st, err := os.Stat(sid); err == nil && !st.IsDir() {
			resumeParams["path"] = sid
		}
		if len(dynamicSpecs) > 0 {
			resumeParams["dynamicTools"] = dynamicSpecs
		}
		hasVtlLoopback := strings.TrimSpace(os.Getenv("VTL_SESSION_URL")) != ""
		if !b.opts.OfficialTrack {
			// L85 + L99: a resumed gateway / direct thread keeps the unelevated Windows sandbox and `vtl` loopback access.
			resumeParams["config"] = map[string]any{
				codexWindowsSandboxConfigKey:  codexWindowsSandboxUnelevated,
				codexSandboxWorkspaceWriteKey: map[string]any{"network_access": true},
			}
		} else if hasVtlLoopback {
			resumeParams["config"] = map[string]any{
				codexSandboxWorkspaceWriteKey: map[string]any{"network_access": true},
			}
		}

		if b.nativeDirect != nil {
			b.nativeDirect.Apply(resumeParams["config"].(map[string]any))
			resumeParams["modelProvider"] = b.nativeDirect.Config["model_provider"]
		}
		var resumeRes struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
			Model string `json:"model"`
		}
		if err := b.codexPeer.Call(ctx, "thread/resume", resumeParams, &resumeRes); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "codex thread/resume failed: " + err.Error()}
		}
		threadID := strings.TrimSpace(resumeRes.Thread.ID)
		if threadID == "" {
			threadID = sid
		}
		sess := &bridgedSession{
			threadID:    threadID,
			cwd:         strings.TrimSpace(p.Cwd),
			tools:       toolMap,
			threadModel: strings.TrimSpace(resumeRes.Model),
		}
		b.mu.Lock()
		b.sessions[threadID] = sess
		b.mu.Unlock()
		b.announceCommands(ctx, sess)

		return acp.SessionNewResult{
			SessionID:     threadID,
			ConfigOptions: b.fetchCodexModelConfigOptions(ctx, ""),
		}, nil
	}
	b.acpPeer.Handle(acp.MethodSessionResume, resumeOrLoad)
	b.acpPeer.Handle(acp.MethodSessionLoad, resumeOrLoad)

	b.acpPeer.Handle(acp.MethodSessionSetMode, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionSetModeParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sid := strings.TrimSpace(p.SessionID)
		if sid == "" || strings.TrimSpace(p.ModeID) == "" {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId and modeId are required"}
		}
		sess := b.lookupSession(sid)
		if sess == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + sid}
		}
		sess.mu.Lock()
		sess.modeID = strings.TrimSpace(p.ModeID)
		sess.mu.Unlock()
		return map[string]any{}, nil
	})

	b.acpPeer.Handle(acp.MethodSessionSetConfig, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionSetConfigOptionParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sid := strings.TrimSpace(p.SessionID)
		if sid == "" {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId is required"}
		}
		sess := b.lookupSession(sid)
		if sess == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + sid}
		}

		switch strings.ToLower(strings.TrimSpace(p.ConfigID)) {
		case "model":
			str, ok := p.Value.(string)
			if !ok || strings.TrimSpace(str) == "" {
				return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "configId \"model\" requires a non-empty string value"}
			}
			val := strings.TrimSpace(str)
			if b.opts.DirectTrack {
				if idx := strings.Index(val, "::"); idx >= 0 && idx+2 < len(val) {
					val = val[idx+2:]
				}
			}
			sess.mu.Lock()
			sess.modelID = val
			sess.mu.Unlock()

		case "effort", "reasoning_effort":
			str, ok := p.Value.(string)
			if !ok {
				return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: fmt.Sprintf("configId %q requires a string value", p.ConfigID)}
			}
			trimmed := strings.ToLower(strings.TrimSpace(str))
			norm := b.codexEffort(trimmed)
			if trimmed == "default" || (trimmed == "none" && norm == "") {
				sess.mu.Lock()
				sess.effort = ""
				sess.mu.Unlock()
				return map[string]any{}, nil
			}
			if norm == "" {
				return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: fmt.Sprintf("invalid effort value %q", str)}
			}
			sess.mu.Lock()
			sess.effort = norm
			sess.mu.Unlock()

		default:
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: fmt.Sprintf("unsupported configId %q", p.ConfigID)}
		}
		return map[string]any{}, nil
	})

	interruptActiveTurn := func(sess *bridgedSession) {
		if sess == nil {
			return
		}
		defer b.interruptSubagents(sess.threadID) // after the turn itself, which would go on without their results
		sess.mu.Lock()
		tw := sess.activeTurn
		sess.mu.Unlock()
		if tw != nil && tw.turnID != "" {
			iCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = b.codexPeer.Call(iCtx, "turn/interrupt", map[string]any{
				"threadId": sess.threadID,
				"turnId":   tw.turnID,
			}, nil)
		}
	}

	b.acpPeer.Handle(acp.MethodSessionSteer, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionSteerParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sid := strings.TrimSpace(p.SessionID)
		if sid == "" {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId is required"}
		}
		sess := b.lookupSession(sid)
		if sess == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + sid}
		}
		inputs := buildCodexPromptInputs(p.Prompt)
		if len(inputs) == 0 {
			return acp.SessionSteerResult{Steered: false}, nil
		}
		sess.mu.Lock()
		tw := sess.activeTurn
		turnID := ""
		if tw != nil {
			turnID = tw.turnID
		}
		sess.mu.Unlock()
		if tw == nil || turnID == "" || b.codexPeer == nil {
			return acp.SessionSteerResult{Steered: false}, nil
		}
		sCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := b.codexPeer.Call(sCtx, "turn/steer", map[string]any{
			"threadId":       sess.threadID,
			"expectedTurnId": turnID,
			"input":          inputs,
		}, nil); err != nil {
			return acp.SessionSteerResult{Steered: false}, nil
		}
		return acp.SessionSteerResult{Steered: true}, nil
	})

	b.acpPeer.OnNotify(acp.MethodSessionCancel, func(_ context.Context, raw json.RawMessage) {
		var p acp.SessionCancelParams
		if json.Unmarshal(raw, &p) == nil && strings.TrimSpace(p.SessionID) != "" {
			interruptActiveTurn(b.lookupSession(p.SessionID))
		}
	})
	b.acpPeer.Handle(acp.MethodSessionCancel, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionCancelParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sid := strings.TrimSpace(p.SessionID)
		if sid == "" {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId is required"}
		}
		sess := b.lookupSession(sid)
		if sess == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + sid}
		}
		interruptActiveTurn(sess)
		return map[string]any{}, nil
	})

	b.acpPeer.Handle(acp.MethodSessionClose, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionCloseParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sid := strings.TrimSpace(p.SessionID)
		if sid == "" {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId is required"}
		}
		b.mu.Lock()
		sess := b.sessions[sid]
		delete(b.sessions, sid)
		b.mu.Unlock()
		if sess == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + sid}
		}

		interruptActiveTurn(sess)

		if b.codexPeer != nil {
			cCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			if err := b.codexPeer.Call(cCtx, "thread/unsubscribe", map[string]any{"threadId": sid}, nil); err != nil {
				// Fallback to `thread/archive` for Codex app-server builds predating `thread/unsubscribe`.
				_ = b.codexPeer.Call(cCtx, "thread/archive", map[string]any{"threadId": sid}, nil)
			}
		}
		return map[string]any{}, nil
	})

	b.acpPeer.Handle(acp.MethodSessionQuota, func(ctx context.Context, _ json.RawMessage) (any, error) {
		return b.queryCodexQuotaFromAgent(ctx)
	})

	b.acpPeer.Handle(acp.MethodSessionCompact, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionCompactParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sess := b.lookupSession(strings.TrimSpace(p.SessionID))
		if sess == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + p.SessionID}
		}
		return b.runCodexCompact(ctx, sess, "")
	})

	b.acpPeer.Handle(acp.MethodSessionPrompt, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionPromptParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sess := b.lookupSession(p.SessionID)
		if sess == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + p.SessionID}
		}

		inputs := sess.withSkillInput(buildCodexPromptInputs(p.Prompt))
		if len(inputs) == 0 {
			return acp.SessionPromptResult{StopReason: "end_turn"}, nil
		}
		if len(p.Prompt) == 1 && strings.TrimSpace(p.Prompt[0].Text) == "/compact" {
			roundID, _ := p.Meta["roundId"].(string)
			if _, err := b.runCodexCompact(ctx, sess, roundID); err != nil {
				return nil, err
			}
			return acp.SessionPromptResult{StopReason: "end_turn"}, nil
		}

		roundID, _ := p.Meta["roundId"].(string)
		tw := &turnWaiter{
			cmdOutputs: make(map[string]*strings.Builder),
			doneCh:     make(chan turnResult, 1),
		}
		sess.noteRoundTurn(roundID)
		sess.mu.Lock()
		sess.activeTurn = tw
		modelID := sess.modelID
		modeID := sess.modeID
		effort := sess.effort
		sess.mu.Unlock()

		defer func() {
			sess.mu.Lock()
			if tw.turnID != "" {
				sess.lastTurnID = tw.turnID
			}
			if sess.activeTurn == tw {
				sess.activeTurn = nil
			}
			sess.mu.Unlock()
		}()

		turnParams := map[string]any{
			"threadId": sess.threadID,
			"input":    inputs,
		}
		if modelID != "" && modelID != "default" {
			turnParams["model"] = modelID
		}
		if effort != "" {
			turnParams["effort"] = effort
		}
		if ap, sp := codexTurnApprovalAndSandbox(modeID, b.opts.OfficialTrack); ap != "" {
			if b.nativeDirect != nil && sp["type"] == "workspaceWrite" {
				if policy, ok := b.nativeDirect.Config[codexSandboxWorkspaceWriteKey].(map[string]any); ok {
					sp["networkAccess"] = policy["network_access"]
				}
			}
			turnParams["approvalPolicy"] = ap
			turnParams["sandboxPolicy"] = sp
		}
		plan := acp.PromptTurnMode(p.Meta) == acp.TurnModePlan
		collab, collabErr := sess.turnCollaborationMode(plan)
		if collabErr != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: collabErr.Error()}
		}
		if collab != nil {
			turnParams["collaborationMode"] = collab
		}

		var turnRes struct {
			Turn struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"turn"`
		}
		if err := b.codexPeer.Call(ctx, "turn/start", turnParams, &turnRes); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "codex turn/start failed: " + err.Error()}
		}
		sess.mu.Lock()
		tw.turnID = turnRes.Turn.ID
		sess.setRoundTurnLocked(turnRes.Turn.ID)
		if collab != nil {
			sess.planTurn = plan
		}
		sess.mu.Unlock()

		select {
		case res := <-tw.doneCh:
			switch res.status {
			case "interrupted":
				return acp.SessionPromptResult{StopReason: "cancelled"}, nil
			case "failed":
				msg := res.errMsg
				if msg == "" {
					msg = "Codex turn failed"
				}
				return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: msg}
			default:
				return acp.SessionPromptResult{StopReason: "end_turn"}, nil
			}
		case <-ctx.Done():
			interruptActiveTurn(sess)
			// Codex still has to end the turn: until then the thread can be neither rolled back nor given a new turn.
			select {
			case <-tw.doneCh:
			case <-time.After(5 * time.Second):
			}
			return acp.SessionPromptResult{StopReason: "cancelled"}, nil
		}
	})
}
