package bridge

import (
	"reflect"
	"testing"
)

func TestTurnCollaborationModePlanThenBackToDefault(t *testing.T) {
	sess := &bridgedSession{threadModel: "gpt-5.5", effort: "high"}

	if mode, err := sess.turnCollaborationMode(false); err != nil || mode != nil {
		t.Fatalf("a normal turn must leave Codex's mode alone: %v %v", mode, err)
	}
	plan, err := sess.turnCollaborationMode(true)
	if err != nil || plan["mode"] != "plan" {
		t.Fatalf("plan = %v %v", plan, err)
	}
	settings := plan["settings"].(map[string]any)
	if settings["model"] != "gpt-5.5" || settings["reasoning_effort"] != "high" || settings["developer_instructions"] != nil {
		t.Fatalf("settings = %v", settings)
	}

	sess.planTurn = true
	sess.modelID = "deepseek-v4.1-flash-1017"
	back, err := sess.turnCollaborationMode(false)
	if err != nil || back["mode"] != "default" || back["settings"].(map[string]any)["model"] != "deepseek-v4.1-flash-1017" {
		t.Fatalf("after a plan turn = %v %v", back, err)
	}

	if _, err := (&bridgedSession{}).turnCollaborationMode(true); err == nil {
		t.Fatal("no model known: the plan mode must fail, not guess")
	}
}

func TestWithSkillInputUsesCodexSkillForm(t *testing.T) {
	sess := &bridgedSession{skillPaths: map[string]string{"pdf-tools": `C:\skills\pdf-tools\SKILL.md`}}
	in := []map[string]any{{"type": "text", "text": "/pdf-tools 拆分 a.pdf"}, {"type": "image", "url": "data:x"}}
	got := sess.withSkillInput(in)
	want := []map[string]any{
		{"type": "text", "text": "$pdf-tools 拆分 a.pdf"},
		{"type": "image", "url": "data:x"},
		{"type": "skill", "name": "pdf-tools", "path": `C:\skills\pdf-tools\SKILL.md`},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if in[0]["text"] != "/pdf-tools 拆分 a.pdf" {
		t.Fatal("the caller's inputs were changed")
	}
	for _, text := range []string{"/compact", "/pdf-toolsx", "用 /pdf-tools"} {
		plain := []map[string]any{{"type": "text", "text": text}}
		if got := sess.withSkillInput(plain); !reflect.DeepEqual(got, plain) {
			t.Fatalf("%q -> %v", text, got)
		}
	}
}
