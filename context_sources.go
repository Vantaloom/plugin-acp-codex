package main

// The user-level skills, instruction / memory files and MCP servers Codex reads. Outside the official subscription
// Vantaloom runs `codex app-server` on a shadow CODEX_HOME (shadow_home.go) that brings in the user's AGENTS.md /
// prompts / rules read-only while keeping auth.json and model caches isolated (H12).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

func resolveUserAndCodexHome() (home, codexHome string, err error) {
	home, err = os.UserHomeDir()
	if err != nil {
		return "", "", fmt.Errorf("resolve home directory: %w", err)
	}
	codexHome = strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	return home, codexHome, nil
}

func codexContextSources(_ context.Context) ([]*acphostv1.AgentContextSource, error) {
	home, codexHome, err := resolveUserAndCodexHome()
	if err != nil {
		return nil, err
	}
	official := adapterkit.OfficialTrackOnly
	var out []*acphostv1.AgentContextSource
	overridePath := filepath.Join(codexHome, "AGENTS.override.md")
	if st, err := os.Stat(overridePath); err == nil && !st.IsDir() {
		out = adapterkit.AppendSource(out, adapterkit.RuleFileSource(overridePath, "user", adapterkit.AllTrackModes))
	} else {
		out = adapterkit.AppendSource(out, adapterkit.RuleFileSource(filepath.Join(codexHome, "AGENTS.md"), "user", adapterkit.AllTrackModes))
	}
	for _, rf := range adapterkit.ScanMarkdownFiles(adapterkit.SourceInstructions, filepath.Join(codexHome, "rules"), "user", adapterkit.AllTrackModes) {
		rf.Writable = true
		out = append(out, rf)
	}
	out = append(out, adapterkit.ScanMarkdownFiles(adapterkit.SourceMemory, filepath.Join(codexHome, "memories"), "user", official)...)
	out = append(out, adapterkit.ScanSkills(filepath.Join(home, ".agents", "skills"), "user", adapterkit.AllTrackModes)...)
	out = append(out, adapterkit.ScanSkills(filepath.Join(codexHome, "skills"), "user", official)...)
	out = append(out, adapterkit.ScanSkills(filepath.Join(codexHome, "skills", ".system"), "system", adapterkit.AllTrackModes)...)
	cfgPath := filepath.Join(codexHome, "config.toml")
	servers, err := codexMcpServers(cfgPath)
	if err != nil {
		// Fault isolation (P0-01): broken config.toml becomes a diagnostic source rather than dropping AGENTS.md/skills.
		out = append(out, &acphostv1.AgentContextSource{
			Kind:   adapterkit.SourceMCP,
			Name:   filepath.Base(cfgPath),
			Path:   cfgPath,
			Scope:  "user",
			Detail: err.Error(),
			Status: "error",
			Modes:  slices.Clone(official),
			Exists: true,
		})
		return out, nil
	}
	return append(out, servers...), nil
}

type codexTomlMcpEntry struct {
	Command        string            `toml:"command"`
	Args           []string          `toml:"args"`
	Env            map[string]string `toml:"env"`
	EnvVars        []string          `toml:"env_vars"`
	URL            string            `toml:"url"`
	BearerTokenEnv string            `toml:"bearer_token_env_var"`
	HTTPHeaders    map[string]string `toml:"http_headers"`
	EnvHTTPHeaders map[string]string `toml:"env_http_headers"`
	Enabled        *bool             `toml:"enabled"`
}

func (e codexTomlMcpEntry) toSource(name, configFile string) *acphostv1.AgentContextSource {
	disabled := e.Enabled != nil && !*e.Enabled
	var decl *acphostv1.AgentContextMcpDecl
	var detail string
	if cmd := strings.TrimSpace(e.Command); cmd != "" {
		detail = cmd
		mergedEnv := map[string]string{}
		for _, passthrough := range e.EnvVars {
			if v := strings.TrimSpace(passthrough); v != "" {
				mergedEnv[v] = "${" + v + "}"
			}
		}
		for k, v := range e.Env {
			mergedEnv[k] = v
		}
		safeEnv, secretEnv := adapterkit.ScrubMCPVariables(mergedEnv)
		decl = &acphostv1.AgentContextMcpDecl{
			Transport:        "stdio",
			Command:          cmd,
			Args:             slices.Clone(e.Args),
			SafeEnv:          safeEnv,
			SecretEnvKeys:    secretEnv,
			DisabledInSource: disabled,
		}
	} else if addr := strings.TrimSpace(e.URL); addr != "" {
		detail = adapterkit.MCPAddressForDisplay(addr)
		mergedHeaders := map[string]string{}
		if bearer := strings.TrimSpace(e.BearerTokenEnv); bearer != "" {
			mergedHeaders["Authorization"] = "Bearer ${" + bearer + "}"
		}
		for h, envName := range e.EnvHTTPHeaders {
			if strings.TrimSpace(h) != "" && strings.TrimSpace(envName) != "" {
				mergedHeaders[strings.TrimSpace(h)] = "${" + strings.TrimSpace(envName) + "}"
			}
		}
		for k, v := range e.HTTPHeaders {
			mergedHeaders[k] = v
		}
		safeHdrs, secretHdrs := adapterkit.ScrubMCPVariables(mergedHeaders)
		decl = &acphostv1.AgentContextMcpDecl{
			Transport:        "http",
			Url:              addr,
			SafeHeaders:      safeHdrs,
			SecretHeaderKeys: secretHdrs,
			DisabledInSource: disabled,
		}
	}
	src := &acphostv1.AgentContextSource{
		Kind:   adapterkit.SourceMCP,
		Name:   name,
		Path:   configFile,
		Scope:  "user",
		Detail: detail,
		Modes:  slices.Clone(adapterkit.OfficialTrackOnly),
		Exists: true,
		Mcp:    decl,
	}
	if disabled {
		src.Status = "disabled"
	}
	return src
}

// codexMcpServers parses `[mcp_servers.<name>]` (including multi-line `args`, inline tables `env = {...}`,
// `http_headers = {...}`, `env_http_headers = {...}`, and nested sub-tables) via `go-toml/v2` (P0-05).
func codexMcpServers(configFile string) ([]*acphostv1.AgentContextSource, error) {
	raw, err := os.ReadFile(configFile)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && len(strings.TrimSpace(string(raw))) == 0) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", configFile, err)
	}
	var doc struct {
		McpServers map[string]codexTomlMcpEntry `toml:"mcp_servers"`
	}
	if err := toml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", configFile, err)
	}
	if len(doc.McpServers) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(doc.McpServers))
	for n := range doc.McpServers {
		if strings.TrimSpace(n) != "" {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	out := make([]*acphostv1.AgentContextSource, 0, len(names))
	for _, n := range names {
		out = append(out, doc.McpServers[n].toSource(n, configFile))
	}
	return out, nil
}
