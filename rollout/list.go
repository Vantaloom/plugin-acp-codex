package rollout

// The agent's own Codex threads for 「导入已有会话」(L45), read only. One thread can have several rollout files: a
// revert starts a new page `rollout-<time>-<thread>_<page>.jsonl` whose session_meta.history_base points at the page it
// continues (its prefix up to a byte offset). The list shows each thread once — its newest page — and leaves out
// sub-agent threads (thread_source "subagent"), which are part of their parent's work, not sessions of their own.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// CodexHomeFor is where an agent's Codex keeps its threads: CODEX_HOME from the agent's own environment variables, else
// this process's, else ~/.codex.
func CodexHomeFor(ov *acphostv1.RuntimeOverrideConfig) string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return adapterkit.OverrideEnvOr(ov, "CODEX_HOME", filepath.Join(os.TempDir(), ".codex"))
	}
	return adapterkit.OverrideEnvOr(ov, "CODEX_HOME", filepath.Join(home, ".codex"))
}

// SessionsDir is the live thread store; archived threads move to ArchivedDir (only read to find an earlier page).
func SessionsDir(codexHome string) string { return filepath.Join(codexHome, "sessions") }
func ArchivedDir(codexHome string) string { return filepath.Join(codexHome, "archived_sessions") }

// Store is where an agent's threads are read from: the live thread folder, and the Codex home around it (thread
// names, archived pages).
type Store struct {
	Home     string
	Sessions string
}

// StoreAt is the standard layout of a Codex home.
func StoreAt(codexHome string) Store { return Store{Home: codexHome, Sessions: SessionsDir(codexHome)} }

// StoreFor is the store 「导入已有会话」 reads for an agent: the folder chosen in the import dialog (L54; a Codex home
// counts as its `sessions`, the home is the folder around it), else CodexHomeFor's.
func StoreFor(ov *acphostv1.RuntimeOverrideConfig) (Store, error) {
	dir, set, err := adapterkit.SessionStoreOverride(ov, "sessions")
	if err != nil {
		return Store{}, err
	}
	if set {
		return Store{Home: filepath.Dir(dir), Sessions: dir}, nil
	}
	return StoreAt(CodexHomeFor(ov)), nil
}

// RolloutFiles lists `rollout-*.jsonl` under a directory tree.
func RolloutFiles(root string) ([]adapterkit.SessionFile, error) {
	var out []adapterkit.SessionFile
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fs.SkipAll
			}
			return err
		}
		name := strings.ToLower(d.Name())
		if d.IsDir() || !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		sf, ok, err := adapterkit.StatSessionFile(p)
		if err != nil {
			return err
		}
		if ok {
			out = append(out, sf)
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return out, nil
}

// historyBase is session_meta.history_base: the earlier page this one continues, up to (not including) a byte offset.
type historyBase struct {
	RolloutID     string `json:"thread_id"`
	EndByteOffset int64  `json:"end_byte_offset"`
}

type sessionMeta struct {
	ID             string          `json:"id"`
	SessionID      string          `json:"session_id"`
	Cwd            string          `json:"cwd"`
	ThreadSource   string          `json:"thread_source"`
	Source         json.RawMessage `json:"source"`
	ParentThreadID string          `json:"parent_thread_id"`
	HistoryBase    *historyBase    `json:"history_base"`
}

func (m *sessionMeta) threadID() string { return firstStr(m.ID, m.SessionID) }

// subagent: a thread a parent agent spawned.
func (m *sessionMeta) subagent() bool {
	if strings.EqualFold(m.ThreadSource, "subagent") || strings.TrimSpace(m.ParentThreadID) != "" {
		return true
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(m.Source, &obj) == nil {
		_, ok := obj["subagent"]
		return ok
	}
	return false
}

// pagePeek is what the list keeps per file to fold the pages of a thread together.
type pagePeek struct {
	firstPrompt string
	continues   bool // has a history_base: not the thread's first page
}

const peekWindow = 256 << 10

// PeekRollout reads a rollout file's list row: thread id, folder, first prompt of this page.
func PeekRollout(path string) (adapterkit.SessionPeek, error) {
	f, err := os.Open(path)
	if err != nil {
		return adapterkit.SessionPeek{}, err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64<<10)
	var (
		peek  adapterkit.SessionPeek
		extra pagePeek
		meta  *sessionMeta
		read  int64
	)
	for read < peekWindow {
		line, rErr := br.ReadBytes('\n')
		read += int64(len(line))
		var env struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(bytes.TrimSpace(line), &env) == nil {
			switch env.Type {
			case "session_meta":
				if meta == nil {
					var m sessionMeta
					if json.Unmarshal(env.Payload, &m) == nil {
						meta = &m
					}
				}
			case "response_item":
				if extra.firstPrompt == "" {
					if text, ok := extractRealUserTextFromResponseItem(env.Payload); ok {
						extra.firstPrompt = text
					}
				}
			}
		}
		if (meta != nil && extra.firstPrompt != "") || rErr == io.EOF {
			break
		}
		if rErr != nil {
			return adapterkit.SessionPeek{}, rErr
		}
	}
	if meta == nil || meta.threadID() == "" {
		// Not a thread file (no session_meta): nothing to list.
		return adapterkit.SessionPeek{Hidden: true}, nil
	}
	peek.ID = strings.ToLower(meta.threadID())
	peek.Cwd = strings.TrimSpace(meta.Cwd)
	peek.Hidden = meta.subagent()
	extra.continues = meta.HistoryBase != nil
	peek.Title = adapterkit.ShortTitle(extra.firstPrompt, 80)
	peek.Extra = extra
	return peek, nil
}

// FoldThreads turns per-file entries into one entry per thread: the newest page stands for it, the size is all its
// pages together, the title is the thread name the person gave it (session_index.jsonl), else the first prompt of its
// first page. A thread with no prompt at all is hidden.
func FoldThreads(entries []adapterkit.SessionEntry, names map[string]string) []adapterkit.SessionEntry {
	byThread := map[string][]adapterkit.SessionEntry{}
	var order []string
	for _, e := range entries {
		if e.ID == "" {
			continue
		}
		if _, seen := byThread[e.ID]; !seen {
			order = append(order, e.ID)
		}
		byThread[e.ID] = append(byThread[e.ID], e)
	}
	out := make([]adapterkit.SessionEntry, 0, len(order))
	for _, id := range order {
		pages := byThread[id]
		leaf := pages[0]
		var size int64
		for _, p := range pages {
			size += p.Size
			if p.ModTime.After(leaf.ModTime) {
				leaf = p
			}
		}
		first := firstPage(pages)
		e := leaf
		e.Size = size
		if e.Cwd == "" {
			e.Cwd = first.Cwd
		}
		e.Title = strings.TrimSpace(names[id])
		if e.Title == "" {
			e.Title = first.Title
		}
		if e.Title == "" {
			e.Title = leaf.Title
		}
		e.Title = adapterkit.ShortTitle(e.Title, 80)
		e.Hidden = leaf.Hidden || e.Title == ""
		out = append(out, e)
	}
	return out
}

// firstPage is the thread's first page: the oldest one that continues no other page (else the oldest page).
func firstPage(pages []adapterkit.SessionEntry) adapterkit.SessionEntry {
	var first *adapterkit.SessionEntry
	for i := range pages {
		p := &pages[i]
		pe, _ := p.Extra.(pagePeek)
		if pe.continues {
			continue
		}
		if first == nil || p.ModTime.Before(first.ModTime) {
			first = p
		}
	}
	if first != nil {
		return *first
	}
	oldest := pages[0]
	for _, p := range pages[1:] {
		if p.ModTime.Before(oldest.ModTime) {
			oldest = p
		}
	}
	return oldest
}

// ThreadNames reads `session_index.jsonl` (thread id → the name the person gave it; the last line for a thread wins).
// A missing index is no names.
func ThreadNames(codexHome string) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(codexHome, "session_index.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var rec struct {
			ID         string `json:"id"`
			ThreadName string `json:"thread_name"`
		}
		if json.Unmarshal(bytes.TrimSpace(line), &rec) == nil && rec.ID != "" {
			names[strings.ToLower(rec.ID)] = rec.ThreadName
		}
	}
	return names, nil
}

// FindThreadLeaf finds the newest page of a thread under the live store.
func FindThreadLeaf(store Store, threadID string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(threadID))
	if id == "" {
		return "", errors.New("thread id is required")
	}
	files, err := RolloutFiles(store.Sessions)
	if err != nil {
		return "", err
	}
	var best adapterkit.SessionFile
	var bestAt time.Time
	for _, f := range files {
		ids := uuidLikeRe.FindAllString(strings.ToLower(filepath.Base(f.Path)), -1)
		if len(ids) == 0 || ids[0] != id {
			continue
		}
		if best.Path == "" || f.ModTime.After(bestAt) {
			best, bestAt = f, f.ModTime
		}
	}
	if best.Path == "" {
		return "", errors.New("no Codex thread " + threadID + " under " + store.Sessions)
	}
	return best.Path, nil
}
