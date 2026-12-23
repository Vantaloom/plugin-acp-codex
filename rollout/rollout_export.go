package rollout

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
	"vantaloom.dev/sdk/go/fsutil"
	"vantaloom.dev/sdk/go/llmwire"
)

// CanonicalRoundsToResponseItems converts `CanonicalRound[]` into OpenAI Responses API `ResponseItem` maps
// ready for `codex app-server` `thread/inject_items` (or `response_item` lines in an exported rollout).
func CanonicalRoundsToResponseItems(rounds []*acphostv1.CanonicalRound) []map[string]any {
	var items []map[string]any
	callSeq := 0

	for _, r := range rounds {
		if r == nil {
			continue
		}
		for _, it := range r.GetItems() {
			if it == nil {
				continue
			}
			switch it.GetKind() {
			case "user":
				var content []map[string]any
				if strings.TrimSpace(it.GetText()) != "" {
					content = append(content, map[string]any{"type": "input_text", "text": it.GetText()})
				}
				if content = append(content, attachedImages(it.GetArgumentsJson())...); len(content) > 0 {
					items = append(items, map[string]any{"type": "message", "role": "user", "content": content})
				}

			case "tool":
				callSeq++
				cid := llmwire.NormalizeToolCallID(it.GetCallId(), "call_")
				if cid == "call_0" {
					cid = fmt.Sprintf("call_vtl_%d", callSeq)
				}
				tName := strings.TrimSpace(it.GetToolName())
				if tName == "" {
					tName = "vantaloom_exec"
				}
				items = append(items,
					map[string]any{
						"type":      "function_call",
						"call_id":   cid,
						"name":      tName,
						"arguments": llmwire.WireSafeToolArguments(it.GetArgumentsJson()),
					},
					map[string]any{
						"type":    "function_call_output",
						"call_id": cid,
						"output":  it.GetOutputText(),
					},
				)

			case "assistant":
				if strings.TrimSpace(it.GetText()) != "" {
					items = append(items, map[string]any{
						"type": "message",
						"role": "assistant",
						"content": []map[string]any{
							{"type": "output_text", "text": it.GetText()},
						},
					})
				}
			}
		}
	}
	return items
}

// attachedImages are the images the user sent with a message, as the host names them in its arguments
// ({"images":[{"mediaType","path"}]}). One that is gone from the disk is said to be, not left out.
func attachedImages(argumentsJSON string) []map[string]any {
	var args struct {
		Images []struct {
			MediaType string `json:"mediaType"`
			Path      string `json:"path"`
		} `json:"images"`
	}
	if strings.TrimSpace(argumentsJSON) == "" || json.Unmarshal([]byte(argumentsJSON), &args) != nil {
		return nil
	}
	var out []map[string]any
	for _, im := range args.Images {
		data, err := os.ReadFile(im.Path)
		if err != nil {
			out = append(out, map[string]any{"type": "input_text", "text": "[" + filepath.Base(im.Path) + ": this image is no longer available]"})
			continue
		}
		out = append(out, map[string]any{"type": "input_image", "image_url": "data:" + im.MediaType + ";base64," + base64.StdEncoding.EncodeToString(data)})
	}
	return out
}

// DefaultRolloutPath computes `<codexHome>/sessions/YYYY/MM/DD/rollout-YYYY-MM-DDThh-mm-ss-<uuid>.jsonl`.
func DefaultRolloutPath(codexHome, sessionUUID string, now time.Time) string {
	if strings.TrimSpace(codexHome) == "" {
		codexHome = DefaultCodexHome()
	}
	utc := now.UTC()
	dir := filepath.Join(
		codexHome,
		"sessions",
		utc.Format("2006"),
		utc.Format("01"),
		utc.Format("02"),
	)
	fname := fmt.Sprintf("rollout-%s-%s.jsonl", utc.Format("2006-01-02T15-04-05"), sessionUUID)
	return filepath.Join(dir, fname)
}

// ExportCodexRollout serializes `rounds` into a dual-track Codex `.jsonl` rollout.
func ExportCodexRollout(destPath, sessionUUID, cwd string, rounds []*acphostv1.CanonicalRound) (string, uint64, error) {
	uuid := NormalizeOrMintUUID(sessionUUID)
	now := time.Now().UTC()
	if strings.TrimSpace(destPath) == "" {
		destPath = DefaultRolloutPath(DefaultCodexHome(), uuid, now)
	}
	cwd = strings.TrimSpace(cwd)
	wsRoots := []string{}
	if cwd != "" {
		wsRoots = []string{cwd}
	}

	var buf strings.Builder
	ordinal := 0
	writeLine := func(ts time.Time, recType string, payload any) error {
		b, err := json.Marshal(map[string]any{
			"timestamp": ts.UTC().Format("2006-01-02T15:04:05.000Z"),
			"ordinal":   ordinal,
			"type":      recType,
			"payload":   payload,
		})
		if err != nil {
			return err
		}
		ordinal++
		buf.Write(b)
		buf.WriteByte('\n')
		return nil
	}

	if err := writeLine(now, "session_meta", map[string]any{
		"id":                      uuid,
		"session_id":              uuid,
		"timestamp":               now.Format("2006-01-02T15:04:05.000Z"),
		"cwd":                     cwd,
		"runtime_workspace_roots": wsRoots,
		"originator":              "vantaloom-v3",
		"cli_version":             "0.172.0",
		"source":                  "vscode",
		"history_mode":            "legacy",
	}); err != nil {
		return "", 0, err
	}

	callSeq := 0
	for rIdx, r := range rounds {
		if r == nil || len(r.GetItems()) == 0 {
			continue
		}
		turnID := NewUUIDv7Like(r.GetStartedAtUnixMs())
		ts := now
		if r.GetStartedAtUnixMs() > 0 {
			ts = time.UnixMilli(r.GetStartedAtUnixMs()).UTC()
		}

		_ = writeLine(ts, "event_msg", map[string]any{
			"type":         "task_started",
			"turn_id":      turnID,
			"root_turn_id": turnID,
			"started_at":   ts.Unix(),
		})

		lastAssistantMsg := ""
		for _, it := range r.GetItems() {
			if it == nil {
				continue
			}
			switch it.GetKind() {
			case "user":
				if strings.TrimSpace(it.GetText()) == "" {
					continue
				}
				_ = writeLine(ts, "event_msg", map[string]any{
					"type":    "user_message",
					"message": it.GetText(),
				})
				_ = writeLine(ts, "response_item", map[string]any{
					"type": "message",
					"role": "user",
					"content": []map[string]any{
						{"type": "input_text", "text": it.GetText()},
					},
				})

			case "thought":
				if strings.TrimSpace(it.GetText()) != "" {
					_ = writeLine(ts, "event_msg", map[string]any{
						"type": "agent_reasoning",
						"text": it.GetText(),
					})
				}

			case "tool":
				callSeq++
				cid := llmwire.NormalizeToolCallID(it.GetCallId(), "call_")
				if cid == "call_0" {
					cid = fmt.Sprintf("call_exp_%d_%d", rIdx+1, callSeq)
				}
				tName := firstStr(it.GetToolName(), "vantaloom_exec")
				_ = writeLine(ts, "response_item", map[string]any{
					"type":      "function_call",
					"call_id":   cid,
					"name":      tName,
					"arguments": llmwire.WireSafeToolArguments(it.GetArgumentsJson()),
				})
				_ = writeLine(ts, "response_item", map[string]any{
					"type":    "function_call_output",
					"call_id": cid,
					"output":  it.GetOutputText(),
				})

			case "assistant":
				if strings.TrimSpace(it.GetText()) == "" {
					continue
				}
				lastAssistantMsg = it.GetText()
				_ = writeLine(ts, "event_msg", map[string]any{
					"type":    "agent_message",
					"message": it.GetText(),
				})
				_ = writeLine(ts, "response_item", map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []map[string]any{
						{"type": "output_text", "text": it.GetText()},
					},
				})
			}
		}

		endTS := ts
		if r.GetEndedAtUnixMs() > 0 {
			endTS = time.UnixMilli(r.GetEndedAtUnixMs()).UTC()
		}
		_ = writeLine(endTS, "event_msg", map[string]any{
			"type":               "task_complete",
			"turn_id":            turnID,
			"last_agent_message": lastAssistantMsg,
		})
	}

	rawBytes := []byte(buf.String())
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return "", 0, err
	}
	if err := fsutil.AtomicWriteFile(destPath, rawBytes, true); err != nil {
		return "", 0, err
	}
	return uuid, uint64(len(rawBytes)), nil
}

// MaterializeDisposableCodexHome creates a temporary `CODEX_HOME` directory for external `codex-acp`
// containing copies of `auth.json` and `config.toml` (so user login works), with zero writes to the user's
// real `~/.codex/sessions`.
func MaterializeDisposableCodexHome(realHome, tempHome, cwd string, priorRounds []*acphostv1.CanonicalRound) (resumeUUID string, err error) {
	if err := os.MkdirAll(tempHome, 0o700); err != nil {
		return "", err
	}
	for _, name := range []string{"auth.json", "config.toml"} {
		src := filepath.Join(realHome, name)
		if st, sErr := os.Stat(src); sErr == nil && !st.IsDir() {
			if cErr := copySmallFile(src, filepath.Join(tempHome, name)); cErr != nil {
				return "", fmt.Errorf("copy codex %s into disposable CODEX_HOME: %w", name, cErr)
			}
		}
	}
	if len(priorRounds) == 0 {
		return "", nil
	}
	uuid := NewUUIDv7Like(time.Now().UnixMilli())
	rolloutPath := DefaultRolloutPath(tempHome, uuid, time.Now().UTC())
	if _, _, err := ExportCodexRollout(rolloutPath, uuid, cwd, priorRounds); err != nil {
		return "", err
	}
	return uuid, nil
}

func copySmallFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	data, err := io.ReadAll(io.LimitReader(in, 4*1024*1024))
	if err != nil {
		return err
	}
	return adapterkit.WritePrivateFile(dst, data)
}
