package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vantaloom.dev/plugins/acp-codex/rollout"
)

func TestCodexCrossPlatformReleaseMatrixSearchDirsAndWorkspacePaths(t *testing.T) {
	cases := []struct {
		goos, goarch string
		wantAsset    string
		wantArchive  string
		wantBin      string
	}{
		{"windows", "amd64", "codex-package-x86_64-pc-windows-msvc.tar.gz", "tar.gz", "bin/codex.exe"},
		{"windows", "arm64", "codex-package-aarch64-pc-windows-msvc.tar.gz", "tar.gz", "bin/codex.exe"},
		{"darwin", "arm64", "codex-package-aarch64-apple-darwin.tar.gz", "tar.gz", "bin/codex"},
		{"darwin", "amd64", "codex-package-x86_64-apple-darwin.tar.gz", "tar.gz", "bin/codex"},
		{"linux", "amd64", "codex-package-x86_64-unknown-linux-musl.tar.gz", "tar.gz", "bin/codex"},
		{"linux", "arm64", "codex-package-aarch64-unknown-linux-musl.tar.gz", "tar.gz", "bin/codex"},
	}
	srv := codexReleaseServer(t)
	for _, tc := range cases {
		res, err := resolveCodexDownload(context.Background(), codexQuery(tc.goos, tc.goarch, "github", "", ""), srv.Client())
		if err != nil {
			t.Fatalf("%s/%s: %v", tc.goos, tc.goarch, err)
		}
		if !strings.HasSuffix(res.GetDownloadUrl(), "/"+tc.wantAsset) || res.GetArchiveFormat() != tc.wantArchive || res.GetBinarySubpath() != tc.wantBin {
			t.Fatalf("%s/%s got %+v", tc.goos, tc.goarch, res)
		}
	}

	darwinDirs := codexExtraSearchDirsFor("darwin", "/Users/alice", "", "")
	for _, want := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		if !slices.Contains(darwinDirs, want) {
			t.Fatalf("darwin ExtraSearchDirs missing %q: %v", want, darwinDirs)
		}
	}
	linuxDirs := codexExtraSearchDirsFor("linux", "/home/alice", "", "")
	if !slices.Contains(linuxDirs, "/usr/local/bin") {
		t.Fatalf("linux ExtraSearchDirs missing /usr/local/bin: %v", linuxDirs)
	}

	if sameCodexPathForOS("linux", "/home/alice/.Codex", "/home/alice/.codex") {
		t.Fatalf("expected case-sensitive Linux path comparison in shadow home")
	}
	if !sameCodexPathForOS("windows", `C:\Users\Alice\.codex`, `c:\users\alice\.CODEX`) {
		t.Fatalf("expected case-insensitive Windows path comparison in shadow home")
	}
	if rollout.SameWorkspacePathForOS("linux", "/srv/Work", "/srv/work") {
		t.Fatalf("expected case-sensitive Linux workspace comparison in rollout listing")
	}

	// P0-05: Multi-line TOML `args`, inline tables `env = {...}`, and trailing comments containing `]`!
	tomlDoc := `
model = "gpt-5.3-codex"

[mcp_servers.filesystem] # [dev-env]
command = "npx"
args = [
  "-y",
  "@modelcontextprotocol/server-filesystem",
  "/srv/work"
]
env = { GITHUB_TOKEN = "ghp_secret123", LOG_LEVEL = "${LOG_LEVEL}" }
`
	cfgFile := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgFile, []byte(tomlDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	parsedServers, err := codexMcpServers(cfgFile)
	if err != nil || len(parsedServers) != 1 {
		t.Fatalf("expected 1 parsed MCP server from multiline/inline-table TOML, got %v, err=%v", parsedServers, err)
	}
	decl := parsedServers[0].GetMcp()
	if decl == nil || len(decl.GetArgs()) != 3 || decl.GetArgs()[1] != "@modelcontextprotocol/server-filesystem" {
		t.Fatalf("expected 3 multiline args preserved, got %+v", decl)
	}
	if !slices.Contains(decl.GetSecretEnvKeys(), "GITHUB_TOKEN") || decl.GetSafeEnv()["LOG_LEVEL"] != "${LOG_LEVEL}" {
		t.Fatalf("expected inline table env scrubbed accurately, got %+v", decl)
	}
	stripped, err := stripCodexTomlMcpServers(tomlDoc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stripCodexTomlMcpServers("model = [unclosed"); err == nil {
		t.Fatal("a config.toml that does not parse must be an error, not an empty config")
	}
	if strings.Contains(stripped, "ghp_secret123") || strings.Contains(stripped, "mcp_servers") {
		t.Fatalf("CRITICAL P0-05 regression: stripCodexTomlMcpServers leaked mcp_servers section: %s", stripped)
	}
	if !strings.Contains(stripped, "gpt-5.3-codex") {
		t.Fatalf("expected non-MCP TOML preferences preserved, got: %s", stripped)
	}
}
