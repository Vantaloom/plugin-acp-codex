package bridge

import (
	"encoding/json"
	"strings"
	"testing"
)

const onePixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

// An image a tool returns reaches Codex next to its text; the row in the flow keeps the text only.
func TestToolResultKeepsImages(t *testing.T) {
	out := parseToolResult(json.RawMessage(`{"content":[
		{"type":"text","text":"a screenshot"},
		{"type":"image","mimeType":"image/jpeg","data":"AAAA"},
		{"type":"resource","resource":{"uri":"x","mimeType":"image/png","blob":"BBBB"}},
		{"type":"resource","resource":{"uri":"y","text":"embedded"}}]}`))
	raw, _ := json.Marshal(out.dynamicToolContent())
	want := `[{"text":"a screenshot\nembedded","type":"inputText"},{"imageUrl":"data:image/jpeg;base64,AAAA","type":"inputImage"},{"imageUrl":"data:image/png;base64,BBBB","type":"inputImage"}]`
	if string(raw) != want {
		t.Fatalf("content for Codex:\n%s\nwant\n%s", raw, want)
	}
	if row, _ := json.Marshal(out.rowUpdate("c1", "vantaloom_read_file")); strings.Contains(string(row), "AAAA") {
		t.Fatalf("the row carries the image: %s", row)
	}
	onlyImage := parseToolResult(json.RawMessage(`{"content":[{"type":"image","data":"AAAA"}]}`))
	if items := onlyImage.dynamicToolContent(); len(items) != 1 || items[0]["imageUrl"] != "data:image/png;base64,AAAA" {
		t.Fatalf("image only: %v", items)
	}
	if items := failedTool("no such file").dynamicToolContent(); len(items) != 1 || items[0]["text"] != "no such file" {
		t.Fatalf("error: %v", items)
	}
}

// On a chat-completions endpoint the images of a step's results follow its tool messages, which take only text.
func TestDirectRelayToolImages(t *testing.T) {
	in := codexResponsesReq{Model: "m", Input: json.RawMessage(`[
		{"type":"function_call","call_id":"c1","name":"look","arguments":"{}"},
		{"type":"function_call","call_id":"c2","name":"look","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":[{"type":"input_text","text":"first"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]},
		{"type":"function_call_output","call_id":"c2","output":"second"},
		{"type":"message","role":"user","content":"next"}]`)}
	raw, _, _, err := buildChatV1FromCodexResponses(in, false)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &body)
	var got []string
	for _, m := range body.Messages {
		got = append(got, m.Role+" "+string(m.Content))
	}
	want := []string{
		`assistant null`, `tool "first"`, `tool "second"`,
		`user [{"image_url":{"url":"data:image/png;base64,AAAA"},"type":"image_url"}]`, `user "next"`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("messages:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The task a sub-agent is given (multi-agent v2) reaches a chat-completions model.
func TestDirectRelaySubagentTask(t *testing.T) {
	in := codexResponsesReq{Model: "m", Input: json.RawMessage(`[{"type":"agent_message","author":"/root","recipient":"/root/look","content":[
		{"type":"input_text","text":"Payload:"},{"type":"encrypted_content","encrypted_content":"count the files"}]}]`)}
	raw, _, _, err := buildChatV1FromCodexResponses(in, false)
	if err != nil || !strings.Contains(string(raw), "count the files") {
		t.Fatalf("the task is lost: %s (%v)", raw, err)
	}
}

// A call to the user's own MCP server: the row keeps its text, not the bytes of its images, and says why it failed.
func TestOwnMCPServerRow(t *testing.T) {
	row := func(item string) string {
		var m map[string]any
		if err := json.Unmarshal([]byte(item), &m); err != nil {
			t.Fatal(err)
		}
		out, _ := json.Marshal(mcpRowOutput(m))
		return string(out)
	}
	if got := row(`{"result":{"content":[{"type":"text","text":"ok"},{"type":"image","mimeType":"image/png","data":"AAAA"}],"structuredContent":null}}`); got != `{"content":[{"text":"ok","type":"text"},{"mimeType":"image/png","type":"image"}],"structuredContent":null}` {
		t.Errorf("result: %s", got)
	}
	if got := row(`{"result":null,"error":{"message":"timed out"}}`); got != `{"content":[{"text":"timed out","type":"text"}],"isError":true}` {
		t.Errorf("failure: %s", got)
	}
	if got := row(`{"query":"x"}`); got != "null" {
		t.Errorf("a web search: %s", got)
	}
}
