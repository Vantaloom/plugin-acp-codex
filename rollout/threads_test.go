package rollout

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

const (
	threadA  = "019a0000-0000-7000-8000-00000000000a"
	pageB    = "019a0000-0000-7000-8000-00000000000b"
	threadS  = "019a0000-0000-7000-8000-00000000005a"
	threadC  = "019a0000-0000-7000-8000-00000000000c"
	missingP = "019a0000-0000-7000-8000-0000000000ff"
)

func rolloutLine(ts, typ, payload string) string {
	return `{"timestamp":"` + ts + `","type":"` + typ + `","payload":` + payload + `}`
}

func userMsg(text string) string {
	return `{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}],"internal_chat_message_metadata_passthrough":{"content_item_metadata":[{"provenance":{"type":"user"}}]}}`
}

func writeRollout(t *testing.T, path string, mod time.Time, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

// A home with: thread A (first page + a page a revert started, continuing A's first two turns), a sub-agent thread S,
// a thread C whose earlier page is gone.
func writeCodexHome(t *testing.T) (home, firstPage, leafPage string) {
	t.Helper()
	home = t.TempDir()
	day := filepath.Join(SessionsDir(home), "2026", "12", "01")
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	firstPage = filepath.Join(day, "rollout-2026-12-01T09-00-00-"+threadA+".jsonl")
	first := []string{
		rolloutLine("2026-12-01T09:00:00.000Z", "session_meta", `{"id":"`+threadA+`","cwd":"/work/a","thread_source":"user","source":"cli"}`),
		rolloutLine("2026-12-01T09:00:00.100Z", "response_item", `{"type":"message","role":"developer","content":[{"type":"input_text","text":"<permissions instructions>x</permissions instructions>"}]}`),
		rolloutLine("2026-12-01T09:00:00.200Z", "response_item", `{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>cwd</environment_context>"}],"internal_chat_message_metadata_passthrough":{"content_item_metadata":[{"provenance":{"type":"harness"}}]}}`),
		rolloutLine("2026-12-01T09:00:01.000Z", "response_item", userMsg("first task")),
		rolloutLine("2026-12-01T09:00:02.000Z", "response_item", `{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking about it"}],"encrypted_content":"zzz"}`),
		rolloutLine("2026-12-01T09:00:02.000Z", "event_msg", `{"type":"agent_reasoning","text":"thinking about it"}`),
		rolloutLine("2026-12-01T09:00:03.000Z", "response_item", `{"type":"function_call","name":"shell","arguments":"{\"command\":[\"ls\"]}","call_id":"call_1"}`),
		rolloutLine("2026-12-01T09:00:04.000Z", "response_item", userMsg("steer: also check tests")),
		rolloutLine("2026-12-01T09:00:05.500Z", "response_item", `{"type":"function_call_output","call_id":"call_1","output":"{\"output\":\"boom\",\"metadata\":{\"exit_code\":2}}"}`),
		rolloutLine("2026-12-01T09:00:06.000Z", "response_item", `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done one"}]}`),
		rolloutLine("2026-12-01T09:10:00.000Z", "response_item", userMsg("second task (to be reverted)")),
		rolloutLine("2026-12-01T09:10:01.000Z", "response_item", `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"reverted answer"}]}`),
	}
	writeRollout(t, firstPage, t0.Add(10*time.Minute), first...)
	// The revert keeps everything before "second task".
	raw, _ := os.ReadFile(firstPage)
	cut := strings.Index(string(raw), rolloutLine("2026-12-01T09:10:00.000Z", "response_item", userMsg("second task (to be reverted)")))

	leafPage = filepath.Join(day, "rollout-2026-12-01T10-00-00-"+threadA+"_"+pageB+".jsonl")
	writeRollout(t, leafPage, t0.Add(time.Hour),
		rolloutLine("2026-12-01T10:00:00.000Z", "session_meta", `{"id":"`+threadA+`","cwd":"/work/a","thread_source":"user","history_base":{"thread_id":"`+threadA+`","end_ordinal_exclusive":9,"end_byte_offset":`+strconv.Itoa(cut)+`}}`),
		rolloutLine("2026-12-01T10:00:01.000Z", "response_item", userMsg("second task, take two")),
		rolloutLine("2026-12-01T10:00:02.000Z", "response_item", `{"type":"custom_tool_call","name":"apply_patch","input":"*** Begin Patch","call_id":"call_2"}`),
		rolloutLine("2026-12-01T10:00:02.250Z", "response_item", `{"type":"custom_tool_call_output","call_id":"call_2","output":"Success"}`),
		rolloutLine("2026-12-01T10:00:03.000Z", "response_item", `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done two"}]}`),
	)

	writeRollout(t, filepath.Join(day, "rollout-2026-12-01T09-30-00-"+threadS+".jsonl"), t0.Add(30*time.Minute),
		rolloutLine("2026-12-01T09:30:00.000Z", "session_meta", `{"id":"`+threadS+`","cwd":"/work/a","thread_source":"subagent","source":{"subagent":{"thread_spawn":{}}},"parent_thread_id":"`+threadA+`"}`),
		rolloutLine("2026-12-01T09:30:01.000Z", "response_item", userMsg("sub-agent work")),
	)
	writeRollout(t, filepath.Join(day, "rollout-2026-12-01T11-00-00-"+threadC+"_"+pageB[:35]+"9.jsonl"), t0.Add(2*time.Hour),
		rolloutLine("2026-12-01T11:00:00.000Z", "session_meta", `{"id":"`+threadC+`","cwd":"/work/c","history_base":{"thread_id":"`+missingP+`","end_ordinal_exclusive":3,"end_byte_offset":100}}`),
		rolloutLine("2026-12-01T11:00:01.000Z", "response_item", userMsg("orphan page")),
	)
	if err := os.WriteFile(filepath.Join(home, "session_index.jsonl"), []byte(
		`{"id":"`+threadA+`","thread_name":"Old name","updated_at":"2026-12-01T09:00:00Z"}`+"\n"+
			`{"id":"`+threadA+`","thread_name":"Revert demo","updated_at":"2026-12-01T10:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return home, firstPage, leafPage
}

func TestListFoldsPagesAndHidesSubagentThreads(t *testing.T) {
	home, _, leafPage := writeCodexHome(t)
	files, err := RolloutFiles(SessionsDir(home))
	if err != nil || len(files) != 4 {
		t.Fatalf("files %d %v", len(files), err)
	}
	pages, err := adapterkit.NewSessionCatalog().Peek(context.Background(), files, PeekRollout)
	if err != nil {
		t.Fatal(err)
	}
	names, err := ThreadNames(home)
	if err != nil {
		t.Fatal(err)
	}
	res := adapterkit.PageSessions(FoldThreads(pages, names), "codex", nil, &acphostv1.AcpAdapterServiceListExternalSessionsRequest{Limit: 10})
	if res.GetTotal() != 2 {
		t.Fatalf("thread A once, thread C once, sub-agent hidden: %+v", res.GetSessions())
	}
	var a *acphostv1.ExternalSessionSummary
	for _, s := range res.GetSessions() {
		if s.GetSessionId() == threadA {
			a = s
		}
	}
	if a == nil || a.GetSourcePath() != leafPage || a.GetTitle() != "Revert demo" || a.GetCwd() != "/work/a" {
		t.Fatalf("thread A row: %+v", a)
	}
	if a.GetSizeBytes() <= uint64(files[0].Size) {
		t.Fatalf("size counts every page: %d", a.GetSizeBytes())
	}
	delete(names, threadA)
	res = adapterkit.PageSessions(FoldThreads(pages, names), "codex", nil, &acphostv1.AcpAdapterServiceListExternalSessionsRequest{Query: "first task"})
	if res.GetTotal() != 1 || res.GetSessions()[0].GetSessionId() != threadA {
		t.Fatalf("without a name the title is the first page's first prompt: %+v", res.GetSessions())
	}
	if leaf, err := FindThreadLeaf(StoreAt(home), threadA); err != nil || leaf != leafPage {
		t.Fatalf("leaf %s %v", leaf, err)
	}
}

func TestImportStitchesThePagesOfAThread(t *testing.T) {
	home, firstPage, leafPage := writeCodexHome(t)
	before, _ := os.ReadFile(firstPage)
	sid, title, cwd, rounds, err := ImportCodexThread(StoreAt(home), leafPage)
	if err != nil {
		t.Fatal(err)
	}
	if sid != threadA || title != "Revert demo" || cwd != "/work/a" {
		t.Fatalf("meta: %s %q %q", sid, title, cwd)
	}
	var got []string
	for _, r := range rounds {
		var parts []string
		for _, it := range r.GetItems() {
			parts = append(parts, it.GetKind()+":"+it.GetText()+it.GetToolName())
		}
		got = append(got, strings.Join(parts, ","))
	}
	want := []string{
		"user:first task,thought:thinking about it,tool:shell",
		"user:steer: also check tests,assistant:done one",
		"user:second task, take two,tool:apply_patch,assistant:done two",
	}
	if strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Fatalf("rounds\n got %q\nwant %q", got, want)
	}
	shell := rounds[0].GetItems()[2]
	if shell.GetOutputText() != "boom" || !shell.GetIsError() || shell.GetDurationMs() != 2500 {
		t.Fatalf("a result after a steering message still pairs with its call: %+v", shell)
	}
	patch := rounds[2].GetItems()[1]
	if patch.GetOutputText() != "Success" || patch.GetDurationMs() != 250 || !strings.Contains(patch.GetArgumentsJson(), "Begin Patch") {
		t.Fatalf("patch: %+v", patch)
	}
	after, _ := os.ReadFile(firstPage)
	if string(before) != string(after) {
		t.Fatal("the source file must not change")
	}
}

func TestImportFailsWhenAnEarlierPageIsMissing(t *testing.T) {
	home, _, _ := writeCodexHome(t)
	leaf, err := FindThreadLeaf(StoreAt(home), threadC)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, _, err = ImportCodexThread(StoreAt(home), leaf)
	if err == nil || !strings.Contains(err.Error(), missingP) {
		t.Fatalf("a missing earlier page fails with its id: %v", err)
	}
}

func TestCodexHomeFollowsTheAgent(t *testing.T) {
	t.Setenv("CODEX_HOME", "/from/env")
	if got := CodexHomeFor(nil); got != "/from/env" {
		t.Fatalf("process env: %s", got)
	}
	ov := &acphostv1.RuntimeOverrideConfig{ExtraEnv: map[string]string{"CODEX_HOME": "/agent/codex"}}
	if got := CodexHomeFor(ov); got != "/agent/codex" {
		t.Fatalf("agent env: %s", got)
	}
}

// L54: the folder chosen in the import dialog — a Codex home or its sessions folder — is where threads, names and
// earlier pages are read; a folder that is gone is an error.
func TestStoreForTheChosenFolder(t *testing.T) {
	home, _, leafPage := writeCodexHome(t)
	for _, chosen := range []string{home, SessionsDir(home)} {
		store, err := StoreFor(&acphostv1.RuntimeOverrideConfig{SessionStoreDir: chosen})
		if err != nil || store.Home != home || store.Sessions != SessionsDir(home) {
			t.Fatalf("chosen %s: %+v %v", chosen, store, err)
		}
		if _, title, _, _, err := ImportCodexThread(store, leafPage); err != nil || title != "Revert demo" {
			t.Fatalf("import from the chosen store: %q %v", title, err)
		}
	}
	if _, err := StoreFor(&acphostv1.RuntimeOverrideConfig{SessionStoreDir: filepath.Join(home, "gone")}); err == nil {
		t.Fatal("a missing chosen folder must be an error")
	}
}
