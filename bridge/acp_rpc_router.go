package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

func isCodexBypassMode(modeID string) bool {
	switch strings.ToLower(strings.TrimSpace(modeID)) {
	case "unrestricted", "turbo", "bypasspermissions", "bypass-permissions", "danger", "bypass", "yolo", "full-auto":
		return true
	default:
		return false
	}
}

func isCodexAutoEditMode(modeID string) bool {
	switch strings.ToLower(strings.TrimSpace(modeID)) {
	case "acceptedits", "accept-edits", "accept_edits", "approval", "auto":
		return true
	default:
		return false
	}
}

func codexTurnApprovalAndSandbox(modeID string, officialTrack bool) (string, map[string]any) {
	switch strings.ToLower(strings.TrimSpace(modeID)) {
	case "unrestricted", "turbo", "bypasspermissions", "bypass-permissions", "danger", "bypass", "yolo", "full-auto":
		return "never", map[string]any{"type": "dangerFullAccess"}
	case "auto":
		if officialTrack {
			return "on-request", map[string]any{"type": "workspaceWrite", "networkAccess": true}
		}
		return "untrusted", map[string]any{"type": "workspaceWrite", "networkAccess": true}
	case "acceptedits", "accept-edits", "accept_edits", "approval":
		return "untrusted", map[string]any{"type": "workspaceWrite", "networkAccess": true}
	case "plan":
		if strings.TrimSpace(os.Getenv("VTL_SESSION_URL")) != "" {
			return "untrusted", map[string]any{"type": "readOnly", "networkAccess": true}
		}
		return "untrusted", map[string]any{"type": "readOnly"}
	default:
		return "", nil
	}
}

func buildCodexPromptInputs(prompt []acp.ContentBlock) []map[string]any {
	var inputs []map[string]any
	for _, cb := range prompt {
		switch strings.ToLower(strings.TrimSpace(cb.Type)) {
		case "image":
			if cb.Data != "" {
				mt := strings.TrimSpace(cb.MimeType)
				if mt == "" {
					mt = "image/png"
				}
				urlVal := cb.Data
				if !strings.HasPrefix(urlVal, "data:") {
					urlVal = "data:" + mt + ";base64," + urlVal
				}
				inputs = append(inputs, map[string]any{
					"type": "image",
					"url":  urlVal,
				})
			} else if strings.TrimSpace(cb.URI) != "" {
				inputs = append(inputs, map[string]any{
					"type": "image",
					"url":  strings.TrimSpace(cb.URI),
				})
			}
		case "resource":
			var res struct {
				URI      string `json:"uri"`
				MimeType string `json:"mimeType"`
				Text     string `json:"text"`
				Blob     string `json:"blob"`
			}
			if len(cb.Resource) > 0 && json.Unmarshal(cb.Resource, &res) == nil {
				mt := strings.TrimSpace(res.MimeType)
				if strings.HasPrefix(strings.ToLower(mt), "image/") && strings.TrimSpace(res.Blob) != "" {
					inputs = append(inputs, map[string]any{
						"type": "image",
						"url":  "data:" + mt + ";base64," + strings.TrimSpace(res.Blob),
					})
					continue
				}
				inputs = append(inputs, map[string]any{
					"type": "text",
					"text": fmt.Sprintf("<attached_resource uri=%q mimeType=%q>\n%s\n</attached_resource>", res.URI, mt, res.Text),
				})
			} else if strings.TrimSpace(cb.Text) != "" {
				inputs = append(inputs, map[string]any{"type": "text", "text": cb.Text})
			}
		case "resource_link":
			label := cb.Name
			if label == "" {
				label = cb.Title
			}
			txt := fmt.Sprintf("<attached_resource_link uri=%q name=%q mimeType=%q/>", cb.URI, label, cb.MimeType)
			if strings.TrimSpace(cb.Text) != "" {
				txt += "\n" + cb.Text
			}
			inputs = append(inputs, map[string]any{"type": "text", "text": txt})
		default:
			if strings.TrimSpace(cb.Text) != "" {
				inputs = append(inputs, map[string]any{
					"type": "text",
					"text": cb.Text,
				})
			}
		}
	}
	return inputs
}

func (b *Bridge) registerACPHandlers() {
	b.acpPeer.Handle(acp.MethodInitialize, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var ip acp.InitializeParams
		if err := json.Unmarshal(raw, &ip); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		b.clientForms.Store(acp.ClientSupportsFormElicitation(ip.ClientCapabilities))
		b.clientInbox.Store(acp.ClientSupportsInbox(ip.ClientCapabilities))
		b.clientSubagents.Store(acp.ClientSupportsSubagents(ip.ClientCapabilities))
		b.clientSubagentOf.Store(acp.ClientIsSubagentHost(ip.ClientCapabilities))
		if err := b.ensureCodexAppServer(ctx); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: err.Error()}
		}
		caps := &acp.AgentCapabilities{
			LoadSession: true,
			PromptCapabilities: &acp.PromptCapabilities{
				Image:           true,
				EmbeddedContext: true,
			},
			McpCapabilities: &acp.McpCapabilities{
				ACP:  true,
				HTTP: true,
			},
			Providers: json.RawMessage(`{}`),
			SessionCapabilities: map[string]any{
				"additionalDirectories": map[string]any{},
				"resume":                map[string]any{},
				"close":                 map[string]any{},
				"rollback":              map[string]any{},
			},
		}
		if !b.opts.OfficialTrack {
			// Gateway / direct: danger reflection through Codex's own thread/sample fork (thread_sample_reflection.go);
			// the fork keeps the thread's tools, so the 「裁决」 tool comes written at the end of the question.
			caps.Meta = acp.DangerReflectionCaps(nil, true)
		}
		// Turns Codex starts by itself (goal continuation) are reported to the host (goal_turns.go, L81).
		// L92: Codex accepts `session/set_config_option("effort")` for the next `turn/start`, while `turn/steer` has no effort parameter.
		caps.Meta = acp.WithEffortCapabilities(acp.WithAgentInitiatedTurns(caps.Meta), "effort", false)
		return acp.InitializeResult{
			ProtocolVersion:   acp.V1ProtocolVersion(),
			AgentInfo:         acp.PeerInfo{Name: "codex-app-server-bridge", Title: "Codex", Version: "3.2.0"},
			AgentCapabilities: caps,
			Capabilities:      caps,
		}, nil
	})

	b.acpPeer.Handle(acp.MethodProvidersSet, func(_ context.Context, raw json.RawMessage) (any, error) {
		if b.opts.OfficialTrack {
			return map[string]any{}, nil
		}
		var p acp.ProviderSetParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		if strings.TrimSpace(p.BaseURL) == "" {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "baseUrl is required"}
		}
		b.mu.Lock()
		b.gatewayBaseURL = strings.TrimSpace(p.BaseURL)
		b.mu.Unlock()
		return map[string]any{}, nil
	})

	b.registerInspect()
	b.registerTaskHandlers()
	b.acpPeer.Handle(acp.MethodSessionRollback, b.handleSessionRollback)

	b.acpPeer.Handle(acp.MethodVantaloomDangerReflection, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.DangerReflectionParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		return b.reflectBySample(ctx, p), nil
	})

	b.acpPeer.Handle(acp.MethodSessionNew, func(ctx context.Context, raw json.RawMessage) (any, error) {
		if err := b.ensureCodexAppServer(ctx); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: err.Error()}
		}
		var p acp.SessionNewParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}

		// 1. Discover Vantaloom `core.harness` tools via MCP-over-ACP / HTTP MCP (fail-fast!)
		toolMap, dynamicSpecs, discErr := b.discoverDynamicTools(ctx, p.McpServers)
		if discErr != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "discover dynamic MCP tools failed: " + discErr.Error()}
		}

		// 2. Build `thread/start` params with `ephemeral: true` (ZERO disk scatter!)
		b.mu.RLock()
		gwURL := b.gatewayBaseURL
		b.mu.RUnlock()

		modelID := ""
		modeID := ""
		effort := ""
		relayFile := ""
		stripNative := b.opts.StripNativeTools
		nativeSearchOff := false
		var contextWindow uint64
		officialTrack := b.opts.OfficialTrack
		directTrack := b.opts.DirectTrack
		directURL := strings.TrimSpace(b.opts.DirectBaseURL)
		if p.Meta != nil {
			if v, ok := p.Meta["modelId"].(string); ok && strings.TrimSpace(v) != "" {
				modelID = strings.TrimSpace(v)
			}
			if v, ok := p.Meta["modeId"].(string); ok && strings.TrimSpace(v) != "" {
				modeID = strings.TrimSpace(v)
			}
			if v, ok := p.Meta["effort"].(string); ok && strings.TrimSpace(v) != "" {
				effort = strings.TrimSpace(v)
			}
			if v, ok := p.Meta["relayItemsFile"].(string); ok && strings.TrimSpace(v) != "" {
				relayFile = strings.TrimSpace(v)
			}
			if v, ok := p.Meta["officialTrack"].(bool); ok {
				officialTrack = v
			}
			if v, ok := p.Meta["directTrack"].(bool); ok {
				directTrack = v
			}
			if v, ok := p.Meta["directBaseUrl"].(string); ok && strings.TrimSpace(v) != "" && !officialTrack && directURL == "" {
				directURL = strings.TrimSpace(v)
			}
			if v, ok := p.Meta["stripNativeTools"].(bool); ok && !officialTrack && !directTrack {
				stripNative = v
			}
			if v, ok := p.Meta["gatewayBaseUrl"].(string); ok && strings.TrimSpace(v) != "" && !officialTrack && !directTrack {
				gwURL = strings.TrimSpace(v)
			}
			if v, ok := p.Meta["nativeWebSearchOff"].(bool); ok && directTrack {
				nativeSearchOff = v
			}
			if v, ok := p.Meta[SessionMetaContextWindow].(float64); ok && v > 0 && !officialTrack && !directTrack {
				contextWindow = uint64(v)
			}
		}
		if officialTrack {
			stripNative = false
			gwURL = ""
			directURL = ""
		} else if directTrack {
			stripNative = false
			gwURL = ""
		}
		preserveNativeFingerprint := officialTrack

		var officialMCP map[string]any
		if officialTrack {
			officialMCP = b.officialMCPServer()
		}
		// H12: what the user has for Codex itself and Vantaloom now mounts (the adapter names them).
		var disabledSkills, disabledMCPs []string
		if raw := strings.TrimSpace(b.opts.DisabledSkillPathsJSON); raw != "" {
			if err := json.Unmarshal([]byte(raw), &disabledSkills); err != nil {
				return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "read the skills to switch off: " + err.Error()}
			}
		}
		if raw := strings.TrimSpace(b.opts.DisabledMCPServersJSON); raw != "" {
			if err := json.Unmarshal([]byte(raw), &disabledMCPs); err != nil {
				return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "read the MCP servers to switch off: " + err.Error()}
			}
		}
		// Which Vantaloom tools Codex gets, and how. Codex without its own tools takes them as dynamicTools, with the
		// host's sub-agent tools; Codex with its own tools takes them as an MCP server, which its sub-agents inherit.
		var offered, dynamicTools []map[string]any
		var toolMount map[string]any
		switch {
		case officialTrack:
			// Its tools come through the user-style MCP server above.
		case directTrack:
			// Codex keeps its own tools — and gets the file tools for a model it does not know, which has no apply_patch
			// (H2, direct_file_tools.go).
			offered = directTrackTools(dynamicSpecs, !b.codexKnowsModel(ctx, directModelSlug(modelID)))
		case stripNative:
			models, err := subagentModelsOf(p.Meta)
			if err != nil {
				return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
			}
			tools, specs, err := b.hostSubagentTools(models)
			if err != nil {
				return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: err.Error()}
			}
			toolMap = mergeTools(toolMap, tools)
			offered = append(dynamicSpecs, specs...)
			dynamicTools = offered
		default:
			// Codex runs commands itself; a gateway model gets no apply_patch, so the file and search tools stay.
			for _, ds := range dynamicSpecs {
				if n, _ := ds["name"].(string); !isBuiltinExecToolName(n) {
					offered = append(offered, ds)
				}
			}
		}
		if len(offered) > 0 && dynamicTools == nil {
			var err error
			if toolMount, err = b.mountTools(toolMap, offered); err != nil {
				return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "serve Vantaloom's tools to Codex: " + err.Error()}
			}
		}
		cfgOverrides := threadConfigOverrides(threadConfigOptions{
			stripNative:        stripNative,
			nativeSearchOff:    nativeSearchOff,
			official:           officialTrack,
			vtlLoopback:        strings.TrimSpace(os.Getenv("VTL_SESSION_URL")) != "",
			officialMCP:        officialMCP,
			toolMount:          toolMount,
			contextWindow:      contextWindow,
			disabledSkillPaths: disabledSkills,
			disabledMCPServers: disabledMCPs,
		})
		// The official subscription's thread stays ephemeral (nothing on disk; its auto mode is Codex's own). Gateway /
		// direct threads persist into the launch's own shadow CODEX_HOME (gone with the launch): a danger reflection
		// samples them through thread/sample, which needs a persistent root thread (fork_reflection.go).
		persistent := !officialTrack
		startParams := map[string]any{
			"ephemeral": !persistent,
		}
		if persistent {
			startParams["historyMode"] = "paginated" // thread/revert works on these threads only (rollback.go)
		}
		if ap, sp := codexTurnApprovalAndSandbox(modeID, officialTrack); ap != "" {
			startParams["approvalPolicy"] = ap
			if spType, _ := sp["type"].(string); spType != "" {
				switch spType {
				case "dangerFullAccess":
					startParams["sandbox"] = "danger-full-access"
				case "workspaceWrite":
					startParams["sandbox"] = "workspace-write"
				case "readOnly":
					startParams["sandbox"] = "read-only"
				}
			}
		}
		if strings.TrimSpace(p.Cwd) != "" {
			startParams["cwd"] = p.Cwd
		}
		if len(p.AdditionalDirectories) > 0 && strings.TrimSpace(p.Cwd) != "" {
			roots := append([]string{p.Cwd}, p.AdditionalDirectories...)
			startParams["runtimeWorkspaceRoots"] = roots
		}
		if !preserveNativeFingerprint && p.SystemPrompt != nil && strings.TrimSpace(p.SystemPrompt.Content) != "" {
			startParams["developerInstructions"] = p.SystemPrompt.Content
		}
		if len(dynamicTools) > 0 {
			startParams["dynamicTools"] = dynamicTools
		}
		var offeredTools []string // for _vantaloom/session/inspect
		for _, ds := range offered {
			if n, _ := ds["name"].(string); n != "" {
				offeredTools = append(offeredTools, n)
			}
		}
		devInstructions, _ := startParams["developerInstructions"].(string)
		if directTrack {
			if idx := strings.Index(modelID, "::"); idx >= 0 && idx+2 < len(modelID) {
				modelID = modelID[idx+2:]
			}
			if b.nativeDirect != nil && (modelID == "" || modelID == "default") {
				modelID = b.nativeDirect.Model()
			}
		}
		if modelID != "" && modelID != "default" {
			startParams["model"] = modelID
		}
		if directTrack && b.nativeDirect != nil {
			b.nativeDirect.Apply(cfgOverrides)
			startParams["modelProvider"] = cfgOverrides["model_provider"]
		} else if directTrack {
			relayV1URL, rErr := b.ensureDirectRelay(directURL)
			if rErr != nil {
				return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "start codex direct relay failed: " + rErr.Error()}
			}
			providerSpec := map[string]any{
				"name":                "Codex Dedicated Direct",
				"base_url":            relayV1URL,
				"env_key":             "VTL_DIRECT_API_KEY",
				"wire_api":            "responses",
				"request_max_retries": 2,
				"stream_max_retries":  2,
			}
			startParams["modelProvider"] = "vantaloom_direct"
			cfgOverrides["model_provider"] = "vantaloom_direct"
			cfgOverrides["model_providers"] = map[string]any{
				"vantaloom_direct": providerSpec,
			}
		} else if v1URL := adapterkit.EnsureV1URL(gwURL); v1URL != "" {
			startParams["modelProvider"] = "vantaloom"
			cfgOverrides["model_provider"] = "vantaloom"
			cfgOverrides["model_providers"] = map[string]any{
				"vantaloom": map[string]any{
					"name":                "Vantaloom Gateway",
					"base_url":            v1URL,
					"env_key":             "VTL_GATEWAY_KEY",
					"wire_api":            "responses",
					"request_max_retries": 2,
					"stream_max_retries":  2,
				},
			}
		}
		if len(cfgOverrides) > 0 {
			startParams["config"] = cfgOverrides
		}

		// Validate and parse `relayFile` BEFORE or right alongside `thread/start`, failing fast on read/JSON errors!
		var relayItems []map[string]any
		if relayFile != "" {
			rawItems, rErr := os.ReadFile(relayFile)
			_ = os.Remove(relayFile)
			if rErr != nil {
				return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: fmt.Sprintf("read codex relay items file %q: %v", relayFile, rErr)}
			}
			if uErr := json.Unmarshal(rawItems, &relayItems); uErr != nil {
				return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: fmt.Sprintf("unmarshal codex relay items file %q: %v", relayFile, uErr)}
			}
		}

		var startRes struct {
			Thread struct {
				ID   string `json:"id"`
				Path string `json:"path"`
			} `json:"thread"`
			Model              string    `json:"model"`
			InstructionSources *[]string `json:"instructionSources"`
		}
		if err := b.codexPeer.Call(ctx, "thread/start", startParams, &startRes); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "codex thread/start failed: " + err.Error()}
		}
		threadID := strings.TrimSpace(startRes.Thread.ID)
		if threadID == "" {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "codex thread/start returned empty thread.id"}
		}

		// 3. Inject relayed cross-agent prior conversation turns directly into Codex's ephemeral memory!
		if len(relayItems) > 0 {
			var injRes map[string]any
			if injErr := b.codexPeer.Call(ctx, "thread/inject_items", map[string]any{
				"threadId": threadID,
				"items":    relayItems,
			}, &injRes); injErr != nil {
				return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "codex thread/inject_items failed: " + injErr.Error()}
			}
		}

		// model/list first: it tells which levels Codex's models really have (codexEffort).
		configOpts := b.fetchCodexModelConfigOptions(ctx, modelID)
		sess := &bridgedSession{
			threadID:        threadID,
			cwd:             p.Cwd,
			modelID:         modelID,
			modeID:          modeID,
			effort:          b.codexEffort(effort),
			tools:           toolMap,
			toolsMounted:    toolMount != nil,
			forkConfig:      forkConfig(cfgOverrides),
			offeredTools:    offeredTools,
			devInstructions: devInstructions,

			instructionSources: startRes.InstructionSources,
			threadModel:        strings.TrimSpace(startRes.Model),
			persistent:         persistent,
			rolloutPath:        strings.TrimSpace(startRes.Thread.Path),
		}
		b.mu.Lock()
		b.sessions[threadID] = sess
		b.mu.Unlock()

		b.announceCommands(ctx, sess)
		return acp.SessionNewResult{
			SessionID:     threadID,
			ConfigOptions: configOpts,
		}, nil
	})

	b.registerACPTurnAndLifecycleHandlers()
}
