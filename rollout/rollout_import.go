package rollout

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
	"vantaloom.dev/sdk/go/llmwire"
)

// maxLineBytes bounds one rollout line (images are inline); a longer line fails the read with the file named.
const maxLineBytes = 64 << 20

// segment is one rollout file of a thread's history: the whole file (limit < 0) or its prefix up to limit bytes.
type segment struct {
	path  string
	limit int64
}

// ImportCodexThread reads a Codex thread into canonical rounds, starting from its newest page (leafPath). A page that
// continues an earlier one (session_meta.history_base) has that page's prefix stitched in front, all the way back to
// the thread's first page, so the conversation is whole; an earlier page that cannot be found fails the import rather
// than giving half a history. Files are only read.
func ImportCodexThread(store Store, leafPath string) (sessionID, title, cwd string, rounds []*acphostv1.CanonicalRound, err error) {
	segs, err := threadLineage(store, leafPath)
	if err != nil {
		return "", "", "", nil, err
	}
	im := newRolloutImporter()
	for _, s := range segs {
		if err := im.readSegment(s); err != nil {
			return "", "", "", nil, err
		}
	}
	im.flush()
	if len(im.rounds) == 0 {
		return "", "", "", nil, fmt.Errorf("%s has no messages to import", leafPath)
	}
	sessionID = im.sessionID
	if sessionID == "" {
		sessionID = NormalizeOrMintUUID(filepath.Base(leafPath))
	}
	title = adapterkit.ShortTitle(im.firstPrompt, 80)
	if names, nErr := ThreadNames(store.Home); nErr == nil {
		if n := strings.TrimSpace(names[strings.ToLower(sessionID)]); n != "" {
			title = n
		}
	}
	return sessionID, title, im.cwd, im.rounds, nil
}

// threadLineage walks history_base links from the newest page back to the first, oldest first.
func threadLineage(store Store, leafPath string) ([]segment, error) {
	segs := []segment{{path: leafPath, limit: -1}}
	seen := map[string]bool{strings.ToLower(filepath.Clean(leafPath)): true}
	cur := leafPath
	for range 64 {
		meta, err := readSessionMeta(cur)
		if err != nil {
			return nil, err
		}
		if meta == nil || meta.HistoryBase == nil || strings.TrimSpace(meta.HistoryBase.RolloutID) == "" {
			return segs, nil
		}
		base, err := findRolloutPage(store, meta.HistoryBase.RolloutID)
		if err != nil {
			return nil, fmt.Errorf("%s continues page %s, which is not in %s or %s: %w", cur, meta.HistoryBase.RolloutID,
				store.Sessions, ArchivedDir(store.Home), err)
		}
		key := strings.ToLower(filepath.Clean(base))
		if seen[key] {
			return nil, fmt.Errorf("%s: its page history loops back to %s", leafPath, base)
		}
		seen[key] = true
		segs = append([]segment{{path: base, limit: meta.HistoryBase.EndByteOffset}}, segs...)
		cur = base
	}
	return nil, fmt.Errorf("%s: more than 64 pages of history", leafPath)
}

func readSessionMeta(path string) (*sessionMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64<<10)
	for range 8 {
		line, rErr := br.ReadBytes('\n')
		var env struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(bytes.TrimSpace(line), &env) == nil && env.Type == "session_meta" {
			var m sessionMeta
			if err := json.Unmarshal(env.Payload, &m); err != nil {
				return nil, fmt.Errorf("%s: session_meta: %w", path, err)
			}
			return &m, nil
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return nil, rErr
		}
	}
	return nil, nil
}

// findRolloutPage finds the file of a page id: `rollout-<time>-<id>.jsonl` (a thread's first page) or
// `rollout-<time>-<thread>_<id>.jsonl` (a page a revert started), live or archived.
func findRolloutPage(store Store, rolloutID string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(rolloutID))
	for _, dir := range []string{store.Sessions, ArchivedDir(store.Home)} {
		files, err := RolloutFiles(dir)
		if err != nil {
			return "", err
		}
		for _, f := range files {
			name := strings.ToLower(strings.TrimSuffix(filepath.Base(f.Path), filepath.Ext(f.Path)))
			ids := uuidLikeRe.FindAllString(name, -1)
			if len(ids) > 0 && ids[len(ids)-1] == id {
				return f.Path, nil
			}
		}
	}
	return "", errors.New("not found")
}

type rolloutImporter struct {
	sessionID, cwd, firstPrompt string
	rounds                      []*acphostv1.CanonicalRound
	cur                         *acphostv1.CanonicalRound
	openCalls                   map[string]*acphostv1.CanonicalTurnItem
	thoughts                    map[string]bool // thought texts of the current round (older Codex wrote each one twice)
}

func newRolloutImporter() *rolloutImporter {
	return &rolloutImporter{openCalls: map[string]*acphostv1.CanonicalTurnItem{}, thoughts: map[string]bool{}}
}

func (im *rolloutImporter) flush() {
	im.cur = nil
	clear(im.thoughts)
}

func (im *rolloutImporter) startRound(at int64) {
	im.flush()
	im.cur = &acphostv1.CanonicalRound{
		RoundId:         fmt.Sprintf("codex-r-%d", len(im.rounds)+1),
		StartedAtUnixMs: at,
		EndedAtUnixMs:   at,
		SourceRuntimeId: "codex",
	}
	im.rounds = append(im.rounds, im.cur)
}

func (im *rolloutImporter) add(it *acphostv1.CanonicalTurnItem) {
	if im.cur == nil {
		im.startRound(it.GetAtUnixMs())
	}
	im.cur.Items = append(im.cur.Items, it)
	if it.GetAtUnixMs() > im.cur.EndedAtUnixMs {
		im.cur.EndedAtUnixMs = it.GetAtUnixMs()
	}
}

func (im *rolloutImporter) addThought(text string, at int64) {
	text = strings.TrimSpace(text)
	if text == "" || im.thoughts[text] {
		return
	}
	im.thoughts[text] = true
	im.add(&acphostv1.CanonicalTurnItem{Kind: "thought", Text: text, AtUnixMs: at})
}

func (im *rolloutImporter) readSegment(s segment) error {
	f, err := os.Open(s.path)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if s.limit >= 0 {
		r = io.LimitReader(f, s.limit)
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), maxLineBytes)
	for sc.Scan() {
		im.readLine(bytes.TrimSpace(sc.Bytes()))
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return fmt.Errorf("%s has a line longer than %d MB", s.path, maxLineBytes>>20)
		}
		return fmt.Errorf("read %s: %w", s.path, err)
	}
	return nil
}

func (im *rolloutImporter) readLine(line []byte) {
	if len(line) == 0 {
		return
	}
	var env struct {
		Timestamp string          `json:"timestamp"`
		Type      string          `json:"type"`
		Payload   json.RawMessage `json:"payload"`
	}
	if json.Unmarshal(line, &env) != nil {
		return
	}
	at := parseISOUnixMs(env.Timestamp)

	switch env.Type {
	case "session_meta":
		var meta sessionMeta
		if json.Unmarshal(env.Payload, &meta) == nil {
			if im.sessionID == "" {
				im.sessionID = meta.threadID()
			}
			if im.cwd == "" {
				im.cwd = strings.TrimSpace(meta.Cwd)
			}
		}

	case "event_msg":
		var ev struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Message string `json:"message"`
		}
		if json.Unmarshal(env.Payload, &ev) == nil && ev.Type == "agent_reasoning" && im.cur != nil {
			im.addThought(firstStr(ev.Text, ev.Message), at)
		}

	case "response_item":
		var item struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			CallID    string          `json:"call_id"`
			Name      string          `json:"name"`
			Arguments string          `json:"arguments"`
			Input     string          `json:"input"`
			Output    json.RawMessage `json:"output"`
			Action    json.RawMessage `json:"action"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Summary []struct {
				Text string `json:"text"`
			} `json:"summary"`
		}
		if json.Unmarshal(env.Payload, &item) != nil {
			return
		}
		switch item.Type {
		case "message":
			switch item.Role {
			case "user":
				text, isReal := extractRealUserTextFromResponseItem(env.Payload)
				if !isReal {
					return
				}
				if im.firstPrompt == "" {
					im.firstPrompt = text
				}
				im.startRound(at)
				im.add(&acphostv1.CanonicalTurnItem{Kind: "user", Text: text, AtUnixMs: at})
			case "assistant":
				var parts []string
				for _, c := range item.Content {
					if strings.TrimSpace(c.Text) != "" {
						parts = append(parts, c.Text)
					}
				}
				if len(parts) > 0 {
					im.add(&acphostv1.CanonicalTurnItem{Kind: "assistant", Text: strings.Join(parts, "\n"), AtUnixMs: at})
				}
			}

		case "reasoning":
			var parts []string
			for _, s := range item.Summary {
				if strings.TrimSpace(s.Text) != "" {
					parts = append(parts, s.Text)
				}
			}
			im.addThought(strings.Join(parts, "\n"), at)

		case "function_call", "custom_tool_call", "local_shell_call", "web_search_call":
			args := item.Arguments
			name := item.Name
			switch item.Type {
			case "custom_tool_call":
				if args == "" && item.Input != "" {
					b, _ := json.Marshal(map[string]string{"input": item.Input})
					args = string(b)
				}
			case "local_shell_call":
				name, args = firstStr(name, "shell"), string(item.Action)
			case "web_search_call":
				name, args = firstStr(name, "web_search"), string(item.Action)
			}
			args = llmwire.WireSafeToolArguments(args)
			cid := firstStr(item.CallID, fmt.Sprintf("call_%d_%d", len(im.rounds), len(im.openCalls)+1))
			ti := &acphostv1.CanonicalTurnItem{
				Kind:          "tool",
				CallId:        cid,
				ToolName:      firstStr(name, "tool"),
				AcpKind:       classifyCodexToolKind(name),
				ArgumentsJson: args,
				AtUnixMs:      at,
			}
			im.add(ti)
			if item.Type != "web_search_call" {
				im.openCalls[cid] = ti
			}

		case "function_call_output", "custom_tool_call_output", "local_shell_call_output":
			out, failed := decodeCodexToolOutput(item.Output)
			if existing, ok := im.openCalls[item.CallID]; ok {
				existing.OutputText, existing.IsError = out, failed
				if at > 0 && existing.GetAtUnixMs() > 0 && at >= existing.GetAtUnixMs() {
					existing.DurationMs = uint64(at - existing.GetAtUnixMs())
				}
				if im.cur != nil && at > im.cur.EndedAtUnixMs {
					im.cur.EndedAtUnixMs = at
				}
				delete(im.openCalls, item.CallID)
			}
		}
	}
}

// decodeCodexToolOutput reads a tool result: plain text, a list of content parts, or (older Codex) a JSON string
// `{"output": "...", "metadata": {"exit_code": N}}` — a non-zero exit code marks the call failed.
func decodeCodexToolOutput(raw json.RawMessage) (string, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		var wrapped struct {
			Output   *string `json:"output"`
			Metadata struct {
				ExitCode *int `json:"exit_code"`
			} `json:"metadata"`
		}
		if strings.HasPrefix(strings.TrimSpace(s), "{") && json.Unmarshal([]byte(s), &wrapped) == nil && wrapped.Output != nil {
			return *wrapped.Output, wrapped.Metadata.ExitCode != nil && *wrapped.Metadata.ExitCode != 0
		}
		return s, false
	}
	var arr []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &arr) == nil {
		var parts []string
		for _, el := range arr {
			switch {
			case el.Text != "":
				parts = append(parts, el.Text)
			case strings.Contains(el.Type, "image"):
				parts = append(parts, "[image]")
			}
		}
		return strings.Join(parts, "\n"), false
	}
	return trimmed, false
}

func classifyCodexToolKind(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "read"):
		return "read"
	case strings.Contains(lower, "glob") || strings.Contains(lower, "grep") || strings.Contains(lower, "search"):
		return "search"
	case strings.Contains(lower, "patch") || strings.Contains(lower, "edit") || strings.Contains(lower, "write"):
		return "edit"
	default:
		return "execute"
	}
}

// parseISOUnixMs reads a rollout timestamp; 0 = none or unreadable.
func parseISOUnixMs(ts string) int64 {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(ts))
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

func firstStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
