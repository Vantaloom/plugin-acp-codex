// Package bridge implements a pure, zero-scatter ACP v1/v2 <-> `codex app-server --stdio` bridge:
//   - Starts official-subscription threads with `ephemeral: true` (ZERO `.jsonl` files, ZERO SQLite rows); gateway /
//     direct threads persist only inside the launch's own shadow CODEX_HOME (removed with the launch) so a danger
//     reflection can `thread/sample` them — Vantaloom's `plugins/conversations` remains the authoritative store.
//   - Injects cross-agent prior conversation turns (`Vantaloom Agent`, earlier runs, imported sessions) directly
//     into Codex's in-memory thread context via `thread/inject_items`.
//   - Hands Codex Vantaloom's tools without writing to `~/.codex`: as `dynamicTools` when its own tools are off, else as
//     an MCP server on the loopback (tool_mount.go), which its sub-agents have too.
package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/proc"
)

// Options configures the ACP <-> `codex app-server` bridge.
type Options struct {
	CodexExecutablePath string
	GatewayBaseURL      string
	DirectBaseURL       string
	DirectAPIKey        string
	DirectHeadersJSON   string
	DirectOptionsJSON   string
	StripNativeTools    bool
	OfficialTrack       bool
	DirectTrack         bool
	// MCPURL / MCPHeadersJSON: official subscription (G6) — Vantaloom's MCP server as a user-added mcp_servers entry.
	MCPURL         string
	MCPHeadersJSON string
	// SkillRoot: official subscription (G6) — a folder of Vantaloom skill folders, added with skills/extraRoots/set.
	SkillRoot string
	// DisabledSkillPathsJSON / DisabledMCPServersJSON (H12): JSON string arrays of native user SKILL.md paths and
	// config.toml MCP server names disabled per-thread when Vantaloom unifies skills and MCP servers.
	DisabledSkillPathsJSON string
	DisabledMCPServersJSON string
}

type turnWaiter struct {
	turnID       string
	sawMsgDelta  bool
	lastErrMsg   string
	retryAttempt int
	cmdOutputs   map[string]*strings.Builder
	planStreamed map[string]bool // plan items whose text already streamed (plan_turn.go)
	doneCh       chan turnResult
	// external: Codex started this turn itself (goal continuation, goal_turns.go); no prompt waits on doneCh.
	external bool
	// compact: this turn is a compaction the user asked for; compactSummary is what it left (compaction.go).
	compact        bool
	compactSummary string
}

type turnResult struct {
	status string // "completed" | "interrupted" | "failed"
	errMsg string
}

type bridgedSession struct {
	steerTail chan struct{}
	threadID  string
	cwd       string
	modelID   string
	modeID    string
	effort    string
	tools     map[string]bridgedMCPTool // codexToolName -> bridgedMCPTool

	toolsMounted    bool     // Codex reaches the tools through the bridge's MCP server (tool_mount.go), not dynamicTools
	offeredTools    []string // the Vantaloom tools Codex was given (codex names)
	devInstructions string   // what Vantaloom appended as developer instructions
	// instructionSources: the AGENTS.md files thread/start reported loading (nil: not reported).
	instructionSources *[]string
	threadModel        string // the model thread/start or thread/resume reported (a collaboration mode names one)

	mu                sync.Mutex
	activeTurn        *turnWaiter
	lastTurnID        string
	lastContextUsed   uint64
	lastContextWindow uint64
	skillPaths        map[string]string // announced skill command (lower-case) -> its SKILL.md (slash_commands.go)
	planTurn          bool              // the last turn ran in the Plan collaboration mode (plan_turn.go)
	// commands: the thread's commands by item id — process id, start, output (command_output.go), guarded by mu.
	commands *commandLog
	// persistent: the thread was started non-ephemeral (gateway / direct), so thread/sample can fork it (L75).
	persistent bool
	forkConfig map[string]any // for a reflection on one of its sub-agents (reflection_fork.go)
	// goal: the thread's goal as last reported; goalTurnKey / goalSeq: the turn its tool call id belongs to and the
	// call's number (goal_turns.go), guarded by mu.
	goal        *acp.GoalSnapshot
	goalTurnKey string
	goalSeq     int
	// reviewCallID: the row of a /review in progress (native_items.go); stdinSeq numbers write_stdin rows; guarded by mu.
	reviewCallID string
	stdinSeq     int
	// turns: every turn of this thread since it started, in order, with its round (rollback.go), guarded by mu.
	turns []threadTurn
	// rolloutPath: the thread's rollout file ("" for an ephemeral thread), guarded by mu.
	rolloutPath string
	// openCompaction: the contextCompaction item in progress ("" none), compactionPre the usage before it;
	// seenCompactions: the context windows whose summary was read (compaction.go). Guarded by mu.
	openCompaction  string
	compactionPre   uint64
	seenCompactions map[string]bool
	recentSummaries summaryHistory
}

// Bridge translates standard ACP JSON-RPC on `(acpIn, acpOut)` to `codex app-server --stdio`.
type Bridge struct {
	opts       Options
	acpPeer    *acp.Peer
	httpClient *http.Client
	mcpSeq     atomic.Uint64

	codexOnce   sync.Once
	codexInitEr error
	codexMP     *proc.ManagedProcess
	codexPeer   *acp.Peer
	codexCancel context.CancelFunc
	codexGone   chan struct{} // closed when the app-server exited
	stderrBuf   bytes.Buffer
	stderrMu    sync.Mutex

	directRelayOnce sync.Once
	directRelay     *directCodexRelay
	directRelayErr  error
	nativeDirect    *DirectConfig

	// catalogSlugs: the models Codex knows (model/list before any thread), looked up once (direct_file_tools.go).
	catalogMu    sync.Mutex
	catalogSlugs map[string]bool
	// reportedEfforts: every thinking level the last picker `model/list` gave a model (L87, codexEffort); under catalogMu.
	reportedEfforts map[string]bool

	// clientForms: the client answers form `elicitation/create` (request_user_input goes there);
	// clientInbox: it answers `_vantaloom/inbox/take` (user interjections, see user_input.go).
	clientForms atomic.Bool
	clientInbox atomic.Bool
	// clientSubagents: it runs sub-agents for this conversation; clientSubagentOf: this conversation is one.
	clientSubagents  atomic.Bool
	clientSubagentOf atomic.Bool

	// The MCP server for the thread's tools (tool_mount.go): its mounts by token, the calls in the flow by id.
	mountMu      sync.Mutex
	mountServer  *http.Server
	mountURL     string
	mounts       map[string]*toolMount
	mountedCalls map[string]*mountedCall

	mu             sync.RWMutex
	gatewayBaseURL string
	sessions       map[string]*bridgedSession // threadID -> bridgedSession
	waitingCalls   map[string]string          // tool call id -> the thread waiting for the host with it (thread_sample_reflection.go)
	forks          map[string]*reflectionFork // threads that only answer a reflection's question (reflection_fork.go)
	subagents      map[string]*subagentThread // sub-agent threadID -> its caller's session + spawn call (subagent_threads.go)
}

func New(acpIn io.Reader, acpOut io.Writer, opts Options) *Bridge {
	b := &Bridge{
		opts: opts,
		acpPeer: acp.NewPeerWithOptions(acpIn, acpOut, acp.PeerOptions{
			MaxFrameBytes: acp.DefaultMaxFrameBytes,
		}),
		httpClient:     &http.Client{Timeout: 10 * time.Minute},
		codexGone:      make(chan struct{}),
		gatewayBaseURL: strings.TrimSpace(opts.GatewayBaseURL),
		sessions:       make(map[string]*bridgedSession),
	}
	b.registerACPHandlers()
	return b
}

func ServeStdio(ctx context.Context, opts Options) error {
	b := New(os.Stdin, os.Stdout, opts)
	defer b.Close()
	return b.ServeACP(ctx)
}

// ServeACP runs the ACP JSON-RPC listener loop on `(acpIn, acpOut)` until the host hangs up or Codex has exited: with
// it went the threads, and the host starts another bridge from the conversation for the next turn.
func (b *Bridge) ServeACP(ctx context.Context) error {
	served := make(chan error, 1)
	go func() { served <- b.acpPeer.Serve(ctx) }()
	select {
	case err := <-served:
		return err
	case <-b.codexGone:
		b.awaitFailedTurns()
		return errors.New("codex app-server exited")
	}
}

// awaitFailedTurns leaves the turns Codex took down with it the time to be answered.
func (b *Bridge) awaitFailedTurns() {
	for deadline := time.Now().Add(3 * time.Second); b.hasActiveTurn() && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // a prompt's answer is written after its handler returned
}

func (b *Bridge) hasActiveTurn() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, s := range b.sessions {
		s.mu.Lock()
		active := s.activeTurn != nil && !s.activeTurn.external
		s.mu.Unlock()
		if active {
			return true
		}
	}
	return false
}

func (b *Bridge) Close() {
	if b.codexCancel != nil {
		b.codexCancel()
	}
	if b.codexMP != nil {
		_ = b.codexMP.GracefulStop(500 * time.Millisecond)
	}
	if b.directRelay != nil {
		b.directRelay.Close()
	}
	b.closeMount()
}

func (b *Bridge) ensureDirectRelay(rawURL string) (string, error) {
	b.directRelayOnce.Do(func() {
		u := strings.TrimSpace(rawURL)
		if u == "" {
			u = strings.TrimSpace(b.opts.DirectBaseURL)
		}
		b.directRelay, b.directRelayErr = startDirectCodexRelay(u, b.opts.DirectAPIKey, b.opts.DirectHeadersJSON)
		if b.directRelay != nil {
			b.directRelay.onRetry = b.notifyActiveTurnsRetry
			b.directRelay.onTerminalErr = b.recordActiveTurnsTerminalErr
		}
	})
	if b.directRelayErr != nil {
		return "", b.directRelayErr
	}
	if b.directRelay == nil {
		return "", errors.New("codex direct track requires a non-empty direct base URL")
	}
	return b.directRelay.V1BaseURL(), nil
}

func (b *Bridge) notifyActiveTurnsRetry(attempt, maxRetries, httpStatus int, msg string) {
	b.mu.RLock()
	var threadIDs []string
	for tid, s := range b.sessions {
		s.mu.Lock()
		if s.activeTurn != nil {
			s.activeTurn.lastErrMsg = msg
			s.activeTurn.retryAttempt = attempt
			threadIDs = append(threadIDs, tid)
		}
		s.mu.Unlock()
	}
	b.mu.RUnlock()

	for _, tid := range threadIDs {
		b.emitACPUpdate(tid, map[string]any{
			"sessionUpdate": "api_retry",
			"content":       acp.TextBlock(msg),
			"_meta": map[string]any{
				"attempt":    attempt,
				"maxRetries": maxRetries,
				"httpStatus": httpStatus,
			},
		})
	}
}

func (b *Bridge) recordActiveTurnsTerminalErr(_ int, msg string) {
	if strings.TrimSpace(msg) == "" {
		return
	}
	b.mu.RLock()
	for _, s := range b.sessions {
		s.mu.Lock()
		if s.activeTurn != nil {
			s.activeTurn.lastErrMsg = msg
		}
		s.mu.Unlock()
	}
	b.mu.RUnlock()
}

func (b *Bridge) writeStderr(p []byte) (int, error) {
	b.stderrMu.Lock()
	if b.stderrBuf.Len()+len(p) > 32*1024 {
		b.stderrBuf.Reset()
	}
	_, _ = b.stderrBuf.Write(p)
	b.stderrMu.Unlock()
	return len(p), nil
}

type stderrSink struct{ b *Bridge }

func (s stderrSink) Write(p []byte) (int, error) { return s.b.writeStderr(p) }

func (b *Bridge) ensureCodexAppServer(parentCtx context.Context) error {
	b.codexOnce.Do(func() {
		if b.opts.DirectTrack && !b.opts.OfficialTrack {
			var headers map[string]string
			if b.opts.DirectHeadersJSON != "" && json.Unmarshal([]byte(b.opts.DirectHeadersJSON), &headers) != nil {
				b.codexInitEr = errors.New("invalid Codex direct headers")
				return
			}
			b.nativeDirect, b.codexInitEr = NativeDirectConfig(b.opts.DirectBaseURL, b.opts.DirectOptionsJSON, strings.TrimSpace(b.opts.DirectAPIKey) != "", headers)
			if b.codexInitEr != nil {
				return
			}
		}
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()

		pCtx, pCancel := context.WithCancel(context.Background())
		b.codexCancel = pCancel
		b.codexPeer = acp.NewPeerWithOptions(outR, inW, acp.PeerOptions{
			MaxFrameBytes: acp.DefaultMaxFrameBytes,
		})
		b.registerCodexServerCallbacks()

		bin := b.opts.CodexExecutablePath
		var prefixArgs []string
		if rawPfx := strings.TrimSpace(os.Getenv("VTL_CODEX_PREFIX_ARGS")); rawPfx != "" {
			_ = json.Unmarshal([]byte(rawPfx), &prefixArgs)
		}
		args := append(append([]string(nil), prefixArgs...), "app-server", "--stdio")

		var env []string
		for _, kv := range os.Environ() {
			key, _, _ := strings.Cut(kv, "=")
			switch strings.ToUpper(key) {
			case "VTL_CODEX_DIRECT_KEY", "VTL_CODEX_DIRECT_HEADERS", DirectOptionsEnv, FrozenOptionsEnv, directKeyEnv:
				continue
			case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY":
				if b.nativeDirect != nil && os.Getenv("VTL_OUTBOUND_PROXY_URL") == "" {
					continue
				}
			}
			env = append(env, kv)
		}
		env = append(env, "VTL_GATEWAY_KEY=vantaloom-local", "VTL_DIRECT_API_KEY=vantaloom-direct-local")
		if b.nativeDirect != nil {
			env = append(env, b.nativeDirect.Env...)
			if key := strings.TrimSpace(b.opts.DirectAPIKey); key != "" {
				env = append(env, directKeyEnv+"="+key)
			}
		}
		mp, err := proc.Start(pCtx, proc.Spec{
			Path:           bin,
			Args:           args,
			Env:            env,
			AllowBreakaway: false,
			Stdin:          inR,
			Stdout:         outW,
			Stderr:         stderrSink{b: b},
		})
		if err != nil {
			pCancel()
			_ = inR.Close()
			_ = inW.Close()
			_ = outR.Close()
			_ = outW.Close()
			b.codexInitEr = err
			return
		}
		b.codexMP = mp

		go func() {
			_ = mp.Wait()
			_ = outW.Close()
			_ = inR.Close()
			b.failAllActiveTurns("codex app-server exited unexpectedly")
			close(b.codexGone)
		}()
		go func() {
			_ = b.codexPeer.Serve(pCtx)
		}()

		initCtx, cancel := context.WithTimeout(parentCtx, 20*time.Second)
		defer cancel()
		var initRes map[string]any
		err = b.codexPeer.Call(initCtx, "initialize", map[string]any{
			"clientInfo": map[string]any{
				"name":    "vantaloom_acp_codex",
				"title":   "Vantaloom ACP Codex Bridge",
				"version": "3.2.0",
			},
			"capabilities": map[string]any{
				"experimentalApi": true,
			},
		}, &initRes)
		if err != nil {
			b.codexInitEr = fmt.Errorf("codex app-server initialize failed: %w", err)
			return
		}
		_ = b.codexPeer.Notify("initialized", nil)
		// Official subscription: the conversation's skills, added the way a client adds skill roots (G6).
		if root := strings.TrimSpace(b.opts.SkillRoot); root != "" {
			var res map[string]any
			if err := b.codexPeer.Call(initCtx, "skills/extraRoots/set", map[string]any{"extraRoots": []string{root}}, &res); err != nil {
				b.codexInitEr = fmt.Errorf("codex skills/extraRoots/set failed: %w", err)
				return
			}
		}
	})
	return b.codexInitEr
}

func (b *Bridge) failAllActiveTurns(reason string) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, s := range b.sessions {
		s.mu.Lock()
		if s.activeTurn != nil {
			select {
			case s.activeTurn.doneCh <- turnResult{status: "failed", errMsg: reason}:
			default:
			}
		}
		s.mu.Unlock()
	}
}

func (b *Bridge) lookupSession(threadID string) *bridgedSession {
	b.mu.RLock()
	s := b.sessions[strings.TrimSpace(threadID)]
	b.mu.RUnlock()
	return s
}

func (b *Bridge) emitACPUpdate(sessionID string, update map[string]any) {
	if b.forkFor(sessionID) != nil {
		return // a reflection's own thread is not part of the conversation
	}
	// A sub-agent thread's update goes out on its caller's session, tagged with the spawn call (subagent_threads.go).
	sessionID, update, _ = b.routeUpdate(sessionID, update)
	_ = b.acpPeer.Notify(acp.MethodSessionUpdate, map[string]any{
		"sessionId": sessionID,
		"update":    update,
	})
}

// IsNativeCodexCLI reports whether `resolvedPath` is the `codex` CLI binary (as opposed to `codex-acp`).
func IsNativeCodexCLI(resolvedPath string) bool {
	base := strings.ToLower(filepath.Base(resolvedPath))
	return !strings.Contains(base, "codex-acp")
}

// ErrMissingCodexPath is returned if `--bridge-codex-app-server` is invoked without a codex binary path.
var ErrMissingCodexPath = errors.New("missing codex executable path after --bridge-codex-app-server")
