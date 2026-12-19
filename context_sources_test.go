package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCodexMcpServersFromConfigToml(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.toml")
	body := `model = "gpt-5"

[mcp_servers.figma]
command = "npx" # comment
args = ["-y", "figma-mcp", "--key", "SECRET"]

[mcp_servers.figma.env]
FIGMA_TOKEN = "SECRET"

[mcp_servers."remote docs"]
url = "https://docs.example.com/mcp?token=SECRET"
enabled = false

[profiles.fast]
model = "gpt-5-mini"
`
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := codexMcpServers(cfg)
	if err != nil || len(got) != 2 {
		t.Fatalf("servers = %v, %v", got, err)
	}
	if got[0].GetName() != "figma" || got[0].GetDetail() != "npx" || got[0].GetStatus() != "" {
		t.Fatalf("figma = %+v", got[0])
	}
	if got[0].GetMcp() == nil || len(got[0].GetMcp().GetSecretEnvKeys()) != 1 || got[0].GetMcp().GetSecretEnvKeys()[0] != "FIGMA_TOKEN" {
		t.Fatalf("figma mcp decl must scrub literal FIGMA_TOKEN: %+v", got[0].GetMcp())
	}
	if got[1].GetName() != "remote docs" || got[1].GetDetail() != "https://docs.example.com/mcp" || got[1].GetStatus() != "disabled" {
		t.Fatalf("remote = %+v", got[1])
	}
	if got[1].GetMcp() == nil || !got[1].GetMcp().GetDisabledInSource() {
		t.Fatalf("remote mcp decl = %+v", got[1].GetMcp())
	}
	if none, err := codexMcpServers(filepath.Join(t.TempDir(), "missing.toml")); err != nil || none != nil {
		t.Fatalf("missing = %v, %v", none, err)
	}
}
