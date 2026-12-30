// Binary `vantaloom-plugin-acp-codex` is a standalone, hot-replaceable ACP client adapter plugin
// providing `acp.adapter.codex` for OpenAI `Codex`:
//   - Supports BOTH standalone `@agentclientprotocol/codex-acp` AND direct `codex` CLI (`codex app-server --stdio`
//     via built-in `--bridge-codex-app-server` mode).
//   - Zero-Scatter Session Truth: Live execution runs in `ephemeral: true` mode (or disposable `CODEX_HOME` for
//     external `codex-acp`) so Codex writes ZERO scattered `.jsonl` or SQLite session files to `~/.codex`!
//   - Cross-Agent Session Import, Export & Live Relay: Imports `~/.codex/sessions/**/rollout-*.jsonl` into
//     Vantaloom's canonical conversation store, relays prior turns from ANY agent (`Vantaloom Agent`, etc.)
//     into Codex via `thread/inject_items`, and exports Vantaloom conversations back to dual-track Codex
//     rollout `.jsonl` files (`"history_mode": "legacy"`).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect"

	"vantaloom.dev/plugins/acp-codex/bridge"
	"vantaloom.dev/plugins/acp-codex/rollout"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
	"vantaloom.dev/sdk/go/llmwire"
)

const flagBridgeAppServer = "--bridge-codex-app-server"

func codexExtraSearchDirs() []string {
	home, _ := os.UserHomeDir()
	var dirs []string
	// OpenAI's installer keeps the current release under $CODEX_HOME/packages/standalone/current (L42).
	if ch := strings.TrimSpace(os.Getenv("CODEX_HOME")); ch != "" {
		dirs = append(dirs, filepath.Join(ch, "packages", "standalone", "current", "bin"))
	}
	return append(dirs, codexExtraSearchDirsFor(runtime.GOOS, home, os.Getenv("LOCALAPPDATA"), os.Getenv("APPDATA"))...)
}

func codexExtraSearchDirsFor(goos, home, localAppData, appData string) []string {
	var dirs []string
	if strings.TrimSpace(home) != "" {
		dirs = append(dirs,
			filepath.Join(home, ".codex", "packages", "standalone", "current", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
		)
	}
	switch goos {
	case "windows":
		if strings.TrimSpace(localAppData) != "" {
			dirs = append(dirs, filepath.Join(localAppData, "Programs", "OpenAI", "Codex", "bin"))
		}
		if strings.TrimSpace(appData) != "" {
			dirs = append(dirs, filepath.Join(appData, "npm"))
		}
	case "darwin":
		dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	default:
		dirs = append(dirs, "/usr/local/bin")
	}
	return dirs
}

func codexAdapterSpec() adapterkit.Spec {
	return adapterkit.Spec{
		DirectURLShape:          llmwire.CLIURLVersioned,
		PluginID:                "official.codex",
		RuntimeID:               "codex",
		DisplayName:             "Codex",
		SortOrder:               20,
		GovernanceTier:          acphostv1.AgentGovernanceTier_AGENT_GOVERNANCE_TIER_L1_STRIPPABLE,
		CandidateBins:           []string{"codex", "codex-acp"},
		DefaultArgs:             nil,
		ExtraSearchDirs:         codexExtraSearchDirs,
		SupportsMcpOverACP:      true,
		SupportsGatewayOverride: true,
		SupportsDirectEndpoint:  true,
		ResolveDownload:         resolveCodexDownload,
		InstallSources:          codexInstallSources,
		// L42: tested range (the app-server bridge was accepted on 0.174.0).
		MinVersion:                   "0.174.0",
		MaxTestedVersion:             "0.180.0",
		VersionedBins:                []string{"codex"},
		InstallHint:                  "npm i -g @openai/codex",
		SupportsSessionImport:        true,
		SupportsSessionExport:        true,
		SupportsHistoryRelay:         true,
		SupportsOfficialSubscription: true,
		HasBuiltinACPBridge:          true,
		HasNativeGoal:                true,
		DefaultTrackMode:             acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION,
		OfficialRelayStrategy:        acphostv1.HistoryRelayStrategy_HISTORY_RELAY_STRATEGY_NATIVE_IN_MEMORY,
		CustomRelayStrategy:          acphostv1.HistoryRelayStrategy_HISTORY_RELAY_STRATEGY_NATIVE_IN_MEMORY,
		SubscriptionProbeRelPaths:    []string{".codex/auth.json", ".codex/config.toml"},
		WorkspaceRuleFiles:           []string{"AGENTS.override.md", "AGENTS.md"},
		WorkspaceRuleFirstWins:       true,
		MCPMountPrefixes:             codexMCPMountPrefixes,
		ToolAssimilationRules:        codexToolAssimilationRules,
		DiscoverAgentCachedModels:    discoverCodexLocalCachedModels,
		ListContextSources:           codexContextSources,
		CustomizeLaunch: func(_ context.Context, req *acphostv1.PrepareLaunchRequest, draft *adapterkit.LaunchDraft) error {
			isOfficial := draft.EffectiveTrackMode == acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION
			isDirect := draft.EffectiveTrackMode == acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT
			// L75: the CLI's own auto mode guards "auto" on the official subscription (「有的全用他们的」); every other track
			// uses the host's auto mode (the CLI asks for each command, builtin.auto-approval answers).
			draft.NativeAutoMode = isOfficial
			rtDir := strings.TrimSpace(req.GetRuntimeDataDir())
			if rtDir == "" {
				return connect.NewError(connect.CodeInvalidArgument, errors.New("runtime_data_dir is required"))
			}
			primaryCwd := ""
			if len(req.GetWorkspaceRoots()) > 0 {
				primaryCwd = req.GetWorkspaceRoots()[0]
			}

			// Mode A: Native `codex` CLI binary -> run built-in zero-scatter `codex app-server --stdio` ACP bridge
			if bridge.IsNativeCodexCLI(draft.ExecutablePath) {
				selfExe, err := os.Executable()
				if err != nil {
					return err
				}
				codexBin := draft.ExecutablePath
				bridgeArgs := []string{flagBridgeAppServer, codexBin}
				if len(draft.AliasPrefixArgs) > 0 {
					rawPfx, err := json.Marshal(draft.AliasPrefixArgs)
					if err != nil {
						return fmt.Errorf("marshal codex alias prefix args: %w", err)
					}
					draft.Env = append(draft.Env, "VTL_CODEX_PREFIX_ARGS="+string(rawPfx))
				}
				draft.ExecutablePath = selfExe
				draft.Args = bridgeArgs
				draft.ForceHTTPMCP = false
				draft.RelayStrategy = acphostv1.HistoryRelayStrategy_HISTORY_RELAY_STRATEGY_NATIVE_IN_MEMORY

				if isOfficial {
					draft.Env = append(draft.Env, "VTL_CODEX_OFFICIAL_TRACK=1")
					draft.SessionNewMeta["officialTrack"] = true
					// G6: Vantaloom's MCP and skills the way a user adds them (official_mount.go).
					draft.MountExtraTools = []string{pluginWebReadTool} // H11: Codex has no page reader
					if !req.GetContextSyncDisabled() {
						draft.Env = append(draft.Env, collectCodexStripEnv(true)...)
					}
					if err := applyCodexOfficialMount(req, draft); err != nil {
						return err
					}
					if _, userCodexHome, hErr := resolveUserAndCodexHome(); hErr == nil && strings.TrimSpace(userCodexHome) != "" {
						draft.NativeDirs = append(draft.NativeDirs, &acphostv1.AcpNativeDirSpec{
							Path:     filepath.Join(userCodexHome, "generated_images"),
							Label:    "Codex · generated_images",
							ReadOnly: true,
						})
					}
				} else {
					// H12-E + L88: Shadow `CODEX_HOME` in non-official tracks (`DIRECT_ENDPOINT` / `CUSTOM_GATEWAY`) lives under
					// the conversation's runtime directory (`acp-runtimes/<convID>/codex-home`), resetting config/rules on each launch
					// while preserving `generated_images/` across restarts until the conversation itself is deleted.
					ephCodexHome := filepath.Join(rtDir, "codex-home")
					if err := resetCodexShadowHomePreservingGeneratedImages(ephCodexHome); err != nil {
						return err
					}
					_, userCodexHome, err := resolveUserAndCodexHome()
					if err != nil {
						return err
					}
					if err := materializeCodexShadowHome(userCodexHome, ephCodexHome, !req.GetContextSyncDisabled()); err != nil {
						return err
					}
					if !req.GetContextSyncDisabled() {
						draft.Env = append(draft.Env, collectCodexStripEnv(false)...)
					}
					draft.Env = append(draft.Env, "CODEX_HOME="+ephCodexHome)
					draft.NativeDirs = append(draft.NativeDirs, &acphostv1.AcpNativeDirSpec{
						Path:     filepath.Join(ephCodexHome, "generated_images"),
						Label:    "Codex · generated_images",
						ReadOnly: false,
					})

					if isDirect {
						directURL := strings.TrimSpace(req.GetDirectBaseUrl())
						if directURL == "" {
							return connect.NewError(connect.CodeInvalidArgument, errors.New("codex DIRECT_ENDPOINT requires a non-empty direct_base_url"))
						}
						options := req.GetUserOverride().GetExtraEnv()[bridge.DirectOptionsEnv]
						native, err := bridge.NativeDirectConfig(directURL, options, strings.TrimSpace(req.GetDirectApiKey()) != "", req.GetDirectHeaders())
						if err != nil {
							return err
						}
						if native != nil {
							if err := configureDirectHome(ephCodexHome, native); err != nil {
								return err
							}
						}
						draft.Env = append(draft.Env,
							"VTL_CODEX_DIRECT_TRACK=1",
							"VTL_CODEX_DIRECT_URL="+directURL,
						)
						if apiKey := strings.TrimSpace(req.GetDirectApiKey()); apiKey != "" {
							draft.Env = append(draft.Env, "VTL_CODEX_DIRECT_KEY="+apiKey)
						}
						if len(req.GetDirectHeaders()) > 0 {
							rawHdrs, err := json.Marshal(req.GetDirectHeaders())
							if err != nil {
								return fmt.Errorf("marshal codex direct headers: %w", err)
							}
							draft.Env = append(draft.Env, "VTL_CODEX_DIRECT_HEADERS="+string(rawHdrs))
						}
						draft.SessionNewMeta["directTrack"] = true
						draft.SessionNewMeta["directBaseUrl"] = directURL
						// Codex keeps its own work tools; the mount carries only Vantaloom's cross-agent tools
						// (installed MCP servers, memory, MCP install). dynamicTools are fixed per thread: a changed
						// set restarts the bridge at the next user message.
						draft.CrossAgentToolsOnly = true
						draft.MountOmitTools = []string{"vantaloom_task_mode", "vantaloom_task_plan", "vantaloom_task_should"}
						// H2: a model Codex does not know gets no apply_patch, so it could only edit files with commands;
						// the mount also lists Vantaloom's file tools and the bridge hands them over for such a model
						// (bridge/direct_file_tools.go). Knowing the model or not depends on the model: a switch restarts.
						draft.MountExtraTools = append(bridge.DirectFileTools(), pluginWebReadTool)
						if !native.NativeSearch(nativeWebSearchWorks(directURL)) {
							// H11 (web_search_mount.go): the hosted web_search needs OpenAI's API; the plugin's search instead.
							draft.SessionNewMeta["nativeWebSearchOff"] = true
							draft.MountExtraTools = append(draft.MountExtraTools, pluginWebSearchTool)
						}
						draft.RestartOnModelChange = true
					} else {
						draft.MountOmitTools = []string{pluginWebSearchTool} // H11: its own web_search, gateway-fulfilled
						if req.GetStripNativeTools() {
							draft.Env = append(draft.Env, "VTL_CODEX_STRIP_NATIVE=1")
							draft.SessionNewMeta["stripNativeTools"] = true
							draft.DispatchesHostSubagents = true // bridge/host_subagents.go
							if models := subagentModelsForBridge(req.GetSubagentModels()); len(models) > 0 {
								draft.SessionNewMeta[bridge.SessionMetaSubagentModels] = models
							}
						}
						if strings.TrimSpace(req.GetGatewayBaseUrl()) != "" {
							draft.Env = append(draft.Env, "VTL_CODEX_GATEWAY_URL="+strings.TrimSpace(req.GetGatewayBaseUrl()))
							draft.SessionNewMeta["gatewayBaseUrl"] = strings.TrimSpace(req.GetGatewayBaseUrl())
						}
						if window := startModelWindow(req); window > 0 {
							draft.SessionNewMeta[bridge.SessionMetaContextWindow] = window
						}
						draft.RestartOnModelChange = knowsAnyWindow(req.GetConversationModels())
						if !req.GetStripNativeTools() {
							// E6 D: the conversation's sub-agent models are what spawn_agent may name (subagent_models.go).
							wrote, err := writeCodexSubagentCatalog(ephCodexHome, req)
							if err != nil {
								return err
							}
							// The catalog leaves the starting model out: another main model needs another catalog.
							draft.RestartOnModelChange = draft.RestartOnModelChange || wrote
						}
					}
				}
				if mid := strings.TrimSpace(req.GetModelId()); mid != "" {
					draft.SessionNewMeta["modelId"] = mid
				}
				if mode := strings.TrimSpace(req.GetModeId()); mode != "" {
					draft.SessionNewMeta["modeId"] = mode
				}
				if eff := strings.TrimSpace(req.GetEffort()); eff != "" {
					draft.SessionNewMeta["effort"] = eff
				}
				if len(req.GetPriorRounds()) > 0 {
					items := rollout.CanonicalRoundsToResponseItems(req.GetPriorRounds())
					if len(items) > 0 {
						rawItems, err := json.Marshal(items)
						if err != nil {
							return err
						}
						relayFile := filepath.Join(rtDir, fmt.Sprintf("codex-relay-items-%d.json", time.Now().UnixNano()))
						if err := adapterkit.WritePrivateFile(relayFile, rawItems); err != nil {
							return err
						}
						draft.SessionNewMeta["relayItemsFile"] = relayFile
						draft.EphemeralCleanupPaths = append(draft.EphemeralCleanupPaths, relayFile)
					}
				}
				return nil
			}

			// Mode B: External `codex-acp` binary -> isolate `CODEX_HOME` inside a disposable ephemeral folder (`0700`/`0600`)
			tempHome := filepath.Join(rtDir, fmt.Sprintf("ephemeral-codex-home-%d", time.Now().UnixNano()))
			resumeUUID, err := rollout.MaterializeDisposableCodexHome(rollout.DefaultCodexHome(), tempHome, primaryCwd, req.GetPriorRounds())
			if err != nil {
				return err
			}
			draft.Env = append(draft.Env, "CODEX_HOME="+tempHome)
			draft.EphemeralCleanupPaths = append(draft.EphemeralCleanupPaths, tempHome)
			draft.NativeDirs = append(draft.NativeDirs, &acphostv1.AcpNativeDirSpec{
				Path:     filepath.Join(tempHome, "generated_images"),
				Label:    "Codex · generated_images",
				ReadOnly: false,
			})
			if resumeUUID != "" {
				draft.ResumeAcpSessionID = resumeUUID
				draft.RelayStrategy = acphostv1.HistoryRelayStrategy_HISTORY_RELAY_STRATEGY_NATIVE_SESSION_LOAD
			}

			codexCfg := map[string]any{}
			if !isOfficial && !isDirect && req.GetStripNativeTools() {
				codexCfg["features"] = map[string]any{"shell_tool": false}
			}
			if isDirect {
				if native, err := bridge.NativeDirectConfig(req.GetDirectBaseUrl(), req.GetUserOverride().GetExtraEnv()[bridge.DirectOptionsEnv], false, nil); err != nil {
					return err
				} else if native != nil && (native.Pirten || req.GetUserOverride().GetExtraEnv()[bridge.DirectOptionsEnv] != "") {
					return errors.New("Pirten 和高级直连设置需要原版 codex，请在运行环境选择 codex 可执行文件")
				}
				directURL := llmwire.NormalizeCLIBaseURL(req.GetDirectBaseUrl(), llmwire.CLIURLVersioned)
				if directURL == "" {
					return connect.NewError(connect.CodeInvalidArgument, errors.New("codex DIRECT_ENDPOINT requires a non-empty direct_base_url"))
				}
				providerSpec := map[string]any{
					"name":     "Codex Dedicated Direct",
					"base_url": directURL,
					"wire_api": "responses",
				}
				apiKey := strings.TrimSpace(req.GetDirectApiKey())
				if apiKey != "" {
					providerSpec["env_key"] = "OPENAI_API_KEY"
					draft.Env = append(draft.Env, "OPENAI_API_KEY="+apiKey)
				}
				if len(req.GetDirectHeaders()) > 0 {
					cleanHeaders := make(map[string]string, len(req.GetDirectHeaders()))
					for k, v := range req.GetDirectHeaders() {
						if strings.TrimSpace(k) != "" {
							cleanHeaders[strings.TrimSpace(k)] = v
						}
					}
					if len(cleanHeaders) > 0 {
						providerSpec["http_headers"] = cleanHeaders
					}
				}
				if !nativeWebSearchWorks(directURL) {
					codexCfg["web_search"] = "disabled" // H11: the hosted tool needs OpenAI's API
				}
				codexCfg["model_provider"] = "vantaloom_direct"
				codexCfg["model_providers"] = map[string]any{
					"vantaloom_direct": providerSpec,
				}
				draft.Env = append(draft.Env, "MODEL_PROVIDER=vantaloom_direct")
			} else if !isOfficial {
				draft.MountOmitTools = []string{pluginWebSearchTool} // H11: its own web_search, gateway-fulfilled
				if v1URL := adapterkit.EnsureV1URL(req.GetGatewayBaseUrl()); v1URL != "" {
					codexCfg["model_provider"] = "vantaloom"
					codexCfg["model_providers"] = map[string]any{
						"vantaloom": map[string]any{
							"name":     "Vantaloom M12 Gateway",
							"base_url": v1URL,
							"env_key":  "OPENAI_API_KEY",
							"wire_api": "responses",
						},
					}
					draft.Env = append(draft.Env, "MODEL_PROVIDER=vantaloom", "OPENAI_API_KEY=vantaloom-local")
				}
			}
			if len(codexCfg) > 0 {
				raw, err := json.Marshal(codexCfg)
				if err != nil {
					return fmt.Errorf("marshal CODEX_CONFIG: %w", err)
				}
				draft.Env = append(draft.Env, "CODEX_CONFIG="+string(raw))
			}
			return nil
		},
		ListExternalSessions:  listCodexThreads,
		ImportExternalSession: importCodexThread,
		ExportExternalSession: func(_ context.Context, req *acphostv1.AcpAdapterServiceExportExternalSessionRequest) (*acphostv1.AcpAdapterServiceExportExternalSessionResponse, error) {
			uuid, bytesWritten, err := rollout.ExportCodexRollout(
				req.GetDestinationPath(),
				req.GetConversationId(),
				req.GetCwd(),
				req.GetRounds(),
			)
			if err != nil {
				return nil, err
			}
			dest := strings.TrimSpace(req.GetDestinationPath())
			if dest == "" {
				dest = rollout.DefaultRolloutPath(rollout.DefaultCodexHome(), uuid, time.Now().UTC())
			}
			return &acphostv1.AcpAdapterServiceExportExternalSessionResponse{
				ExportedSessionId: uuid,
				ExportedPath:      dest,
				BytesWritten:      bytesWritten,
			}, nil
		},
	}
}

func pirtenSpec() adapterkit.Spec {
	spec := codexAdapterSpec()
	spec.PluginID = "official.pirten-codex"
	spec.RuntimeID = "pirten-codex"
	spec.DisplayName = "Pirten Codex"
	spec.SortOrder++
	spec.SupportsOfficialSubscription = false
	spec.SupportsGatewayOverride = false
	spec.DefaultTrackMode = acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT
	spec.CandidateBins = []string{"codex"}
	spec.SubscriptionProbeRelPaths = nil
	spec.DiscoverAgentCachedModels = nil
	launch := spec.CustomizeLaunch
	spec.CustomizeLaunch = func(ctx context.Context, req *acphostv1.PrepareLaunchRequest, draft *adapterkit.LaunchDraft) error {
		if draft.EffectiveTrackMode != spec.DefaultTrackMode || !bridge.IsNativeCodexCLI(draft.ExecutablePath) {
			return errors.New("Pirten Codex 需要原版 codex 和专属直连模式")
		}
		if !bridge.IsPirten(req.GetDirectBaseUrl()) {
			return errors.New("Pirten Codex 仅支持 https://api.pirten.com 或 https://free.pirten.com 的 Responses 端点")
		}
		if strings.TrimSpace(req.GetDirectApiKey()) == "" {
			return errors.New("请在 Pirten Codex 设置中填写 API Key")
		}
		return launch(ctx, req, draft)
	}
	return spec
}

func main() {
	for i := 1; i < len(os.Args); i++ {
		if os.Args[i] == flagBridgeAppServer && i+1 < len(os.Args) {
			codexBin := os.Args[i+1]
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			_ = bridge.ServeStdio(ctx, bridge.Options{
				CodexExecutablePath:    codexBin,
				GatewayBaseURL:         os.Getenv("VTL_CODEX_GATEWAY_URL"),
				DirectBaseURL:          os.Getenv("VTL_CODEX_DIRECT_URL"),
				DirectAPIKey:           os.Getenv("VTL_CODEX_DIRECT_KEY"),
				DirectHeadersJSON:      os.Getenv("VTL_CODEX_DIRECT_HEADERS"),
				DirectOptionsJSON:      os.Getenv(bridge.DirectOptionsEnv),
				StripNativeTools:       os.Getenv("VTL_CODEX_STRIP_NATIVE") == "1",
				OfficialTrack:          os.Getenv("VTL_CODEX_OFFICIAL_TRACK") == "1",
				MCPURL:                 os.Getenv("VTL_CODEX_MCP_URL"),
				MCPHeadersJSON:         os.Getenv("VTL_CODEX_MCP_HEADERS"),
				SkillRoot:              os.Getenv("VTL_CODEX_SKILL_ROOT"),
				DisabledSkillPathsJSON: os.Getenv("VTL_CODEX_DISABLE_SKILL_PATHS"),
				DisabledMCPServersJSON: os.Getenv("VTL_CODEX_DISABLE_MCP_NAMES"),
				DirectTrack:            os.Getenv("VTL_CODEX_DIRECT_TRACK") == "1",
			})
			return
		}
	}

	if os.Getenv("VTL_PLUGIN_ID") == "official.pirten-codex" {
		runPirten()
		return
	}
	adapterkit.RunAdapterPlugin(codexAdapterSpec())
}

// discoverCodexLocalCachedModels ONLY reads models cached on disk by Codex itself (`~/.codex/models_cache.json`).
func discoverCodexLocalCachedModels() []*acphostv1.OfficialModelOption {
	cacheFile := filepath.Join(rollout.DefaultCodexHome(), "models_cache.json")
	raw, err := os.ReadFile(cacheFile)
	if err != nil || len(raw) == 0 {
		return nil
	}
	return codexModelsFromCache(raw)
}

// codexModelsFromCache reads Codex's `models_cache.json`: its models with their thinking levels (L87).
func codexModelsFromCache(raw []byte) []*acphostv1.OfficialModelOption {
	var parsed struct {
		Models []struct {
			Slug        string `json:"slug"`
			DisplayName string `json:"display_name"`
			Description string `json:"description"`
			Hidden      bool   `json:"hidden"`
			IsDefault   bool   `json:"is_default"`
			// L87: Codex's ModelInfo — the model's levels (lowest first) and default.
			SupportedReasoningLevels *[]struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
			DefaultReasoningLevel string `json:"default_reasoning_level"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &parsed) != nil || len(parsed.Models) == 0 {
		return nil
	}
	var out []*acphostv1.OfficialModelOption
	seen := make(map[string]struct{})
	for _, m := range parsed.Models {
		if m.Hidden {
			continue
		}
		slug := strings.TrimSpace(m.Slug)
		if slug == "" {
			continue
		}
		if _, dup := seen[slug]; dup {
			continue
		}
		seen[slug] = struct{}{}
		label := strings.TrimSpace(m.DisplayName)
		if label == "" {
			label = slug
		}
		opt := &acphostv1.OfficialModelOption{
			Id:          slug,
			Label:       label,
			Description: strings.TrimSpace(m.Description),
			IsDefault:   m.IsDefault,
		}
		if m.SupportedReasoningLevels != nil {
			opt.EffortsReported = true
			for _, l := range *m.SupportedReasoningLevels {
				if e := strings.TrimSpace(l.Effort); e != "" && !slices.Contains(opt.SupportedEfforts, e) {
					opt.SupportedEfforts = append(opt.SupportedEfforts, e)
				}
			}
			if d := strings.TrimSpace(m.DefaultReasoningLevel); slices.Contains(opt.SupportedEfforts, d) {
				opt.DefaultEffort = d
			}
		}
		out = append(out, opt)
	}
	return out
}
