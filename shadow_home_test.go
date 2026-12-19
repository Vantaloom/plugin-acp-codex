package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMaterializeCodexShadowHomeIsolatesAuthAndHonorsSync(t *testing.T) {
	userCodex := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		p := filepath.Join(userCodex, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("AGENTS.md", "# User Codex Rules\n")
	mustWrite("prompts/review.md", "prompt")
	mustWrite("rules/safety.md", "rule")
	mustWrite("skills/my-skill/SKILL.md", "---\nname: my-skill\ndescription: s\n---\n")
	mustWrite("skills/.system/builtin/SKILL.md", "---\nname: builtin\ndescription: b\n---\n")
	mustWrite("auth.json", `{"access_token":"REAL_OAUTH"}`)
	mustWrite("models_cache.json", `{"models":[]}`)
	mustWrite("models_cache.cli.json", `{"models":[]}`)
	mustWrite("sessions/2026/rollout-1.jsonl", `{}`)
	mustWrite("config.toml", "model = \"gpt-5\"\n\n[mcp_servers.figma]\ncommand = \"npx\"\n\n[mcp_servers.figma.env]\nKEY = \"SECRET\"\n\n[profiles.fast]\nmodel = \"gpt-5-mini\"\n")

	// Case 1: syncEnabled = true -> AGENTS.md, prompts, rules, non-MCP config.toml present; skills, mcp_servers, auth.json, models_cache*, sessions absent!
	shadowOn := filepath.Join(t.TempDir(), "shadow-on")
	if err := materializeCodexShadowHome(userCodex, shadowOn, true); err != nil {
		t.Fatal(err)
	}
	for _, present := range []string{"AGENTS.md", "prompts/review.md", "rules/safety.md", "config.toml"} {
		if _, err := os.Stat(filepath.Join(shadowOn, filepath.FromSlash(present))); err != nil {
			t.Fatalf("expected %s in shadow home: %v", present, err)
		}
	}
	for _, absent := range []string{"auth.json", "models_cache.json", "models_cache.cli.json", "sessions", "skills"} {
		if _, err := os.Stat(filepath.Join(shadowOn, filepath.FromSlash(absent))); !os.IsNotExist(err) {
			t.Fatalf("%s must never enter shadow home when sync is enabled", absent)
		}
	}
	cfgOn, err := os.ReadFile(filepath.Join(shadowOn, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfgOn), "mcp_servers") || !strings.Contains(string(cfgOn), `[profiles.fast]`) {
		t.Fatalf("stripped config.toml = %q", cfgOn)
	}

	// Removing shadow home must leave userCodex 100% intact.
	if err := os.RemoveAll(shadowOn); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(userCodex, "auth.json")); err != nil || !strings.Contains(string(raw), "REAL_OAUTH") {
		t.Fatalf("user auth.json touched after removing shadow home: %v", err)
	}

	// Case 2: syncEnabled = false -> skills (excluding .system) and mcp_servers in config.toml are kept; auth.json still excluded!
	shadowOff := filepath.Join(t.TempDir(), "shadow-off")
	if err := materializeCodexShadowHome(userCodex, shadowOff, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(shadowOff, "skills", "my-skill", "SKILL.md")); err != nil {
		t.Fatalf("expected user skill in shadow home when sync is off: %v", err)
	}
	if _, err := os.Stat(filepath.Join(shadowOff, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("auth.json must never enter shadow home even when sync is off")
	}
	cfgOff, err := os.ReadFile(filepath.Join(shadowOff, "config.toml"))
	if err != nil || !strings.Contains(string(cfgOff), `[mcp_servers.figma]`) {
		t.Fatalf("expected mcp_servers preserved when sync is off: %q, %v", cfgOff, err)
	}
}
