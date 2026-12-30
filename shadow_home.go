package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"vantaloom.dev/plugins/acp-codex/bridge"
	"vantaloom.dev/sdk/go/acp/adapterkit"
	"vantaloom.dev/sdk/go/fsutil"
)

// H12-E: Shadow CODEX_HOME for gateway and direct-endpoint tracks.
func sameCodexPathForOS(goos, a, b string) bool {
	return fsutil.SameWorkspacePathForOS(goos, a, b)
}

func codexPathKeyForOS(goos, p string) string {
	return fsutil.CanonicalWorkspacePathForOS(goos, p)
}

// resetCodexShadowHomePreservingGeneratedImages clears stale config/rules/skills from a conversation's shadow
// CODEX_HOME before re-materializing user rules, while keeping `generated_images/` intact across subprocess restarts
// (the whole runtime dir is deleted when the conversation itself is deleted).
func resetCodexShadowHomePreservingGeneratedImages(dstHome string) error {
	entries, err := os.ReadDir(dstHome)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read shadow codex home %s: %w", dstHome, err)
	}
	for _, e := range entries {
		if e.Name() == "generated_images" {
			continue
		}
		if rmErr := os.RemoveAll(filepath.Join(dstHome, e.Name())); rmErr != nil {
			return fmt.Errorf("clean shadow codex home entry %s: %w", e.Name(), rmErr)
		}
	}
	return nil
}

// materializeCodexShadowHome fills a gateway / direct-endpoint launch's CODEX_HOME with what the user wrote for Codex
// (AGENTS.md, prompts, rules; skills and MCP servers only when this agent's sync is off) and nothing of its login,
// model caches or sessions. What the user does not have is skipped; anything that fails is an error (R3: the agent
// would otherwise start without the user's instructions or preferences, silently).
func materializeCodexShadowHome(userCodexHome, dstHome string, syncEnabled bool) error {
	if err := os.MkdirAll(dstHome, 0o700); err != nil {
		return fmt.Errorf("create shadow codex home: %w", err)
	}
	cleanSrc := filepath.Clean(strings.TrimSpace(userCodexHome))
	cleanDst := filepath.Clean(strings.TrimSpace(dstHome))
	if cleanSrc == "" || cleanSrc == "." {
		return errors.New("the user's codex home is unknown")
	}
	if sameCodexPathForOS(runtime.GOOS, cleanSrc, cleanDst) {
		return nil
	}
	st, err := os.Stat(cleanSrc)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // Codex never ran for this user: nothing to bring in
	}
	if err != nil {
		return fmt.Errorf("stat the user's codex home: %w", err)
	}
	if !st.IsDir() {
		return fmt.Errorf("the user's codex home %s is not a folder", cleanSrc)
	}
	for _, f := range []string{"AGENTS.override.md", "AGENTS.md"} {
		if err := adapterkit.CopyUserFileIfPresent(filepath.Join(cleanSrc, f), filepath.Join(cleanDst, f)); err != nil {
			return fmt.Errorf("bring the user's %s into the shadow codex home: %w", f, err)
		}
	}
	for _, dir := range []string{"prompts", "rules"} {
		if err := adapterkit.CopyUserTreeIfPresent(filepath.Join(cleanSrc, dir), filepath.Join(cleanDst, dir)); err != nil {
			return fmt.Errorf("bring the user's %s into the shadow codex home: %w", dir, err)
		}
	}
	if !syncEnabled {
		if err := adapterkit.CopyUserTreeIfPresent(filepath.Join(cleanSrc, "skills"), filepath.Join(cleanDst, "skills"), ".system"); err != nil {
			return fmt.Errorf("bring the user's skills into the shadow codex home: %w", err)
		}
		if err := adapterkit.CopyUserFileIfPresent(filepath.Join(cleanSrc, "config.toml"), filepath.Join(cleanDst, "config.toml")); err != nil {
			return fmt.Errorf("bring the user's config.toml into the shadow codex home: %w", err)
		}
		return nil
	}
	// Sync on: the user's preferences from config.toml without its [mcp_servers] (Vantaloom mounts those).
	raw, err := os.ReadFile(filepath.Join(cleanSrc, "config.toml"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the user's config.toml: %w", err)
	}
	stripped, err := stripCodexTomlMcpServers(string(raw))
	if err != nil {
		return err
	}
	if strings.TrimSpace(stripped) == "" {
		return nil
	}
	return adapterkit.WritePrivateFile(filepath.Join(cleanDst, "config.toml"), []byte(stripped))
}

// stripCodexTomlMcpServers parses `doc` with `go-toml/v2`, deletes the `mcp_servers` tree completely (regardless of
// inline tables, dotted keys, or trailing comments containing `]`), and serializes the remaining user preferences.
// A document that does not parse is an error (Codex itself would refuse it), never a silently empty config.
func stripCodexTomlMcpServers(doc string) (string, error) {
	if strings.TrimSpace(doc) == "" {
		return "", nil
	}
	var root map[string]any
	if err := toml.Unmarshal([]byte(doc), &root); err != nil {
		return "", fmt.Errorf("the user's config.toml does not parse: %w", err)
	}
	delete(root, "mcp_servers")
	if len(root) == 0 {
		return "", nil
	}
	out, err := toml.Marshal(root)
	if err != nil {
		return "", fmt.Errorf("write back the user's config.toml preferences: %w", err)
	}
	return string(out), nil
}

// app-server discovers models before thread/start. Set the same provider in
// its private home, replacing any stale provider credentials from user config.
func configureDirectHome(home string, settings *bridge.DirectConfig) error {
	path := filepath.Join(home, "config.toml")
	root := map[string]any{}
	raw, err := os.ReadFile(path)
	if err == nil {
		if err := toml.Unmarshal(raw, &root); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	settings.Apply(root)
	raw, err = toml.Marshal(root)
	if err != nil {
		return err
	}
	return adapterkit.WritePrivateFile(path, raw)
}

func collectCodexStripEnv(includeCodexHome bool) []string {
	home, codexHome, err := resolveUserAndCodexHome()
	if err != nil {
		return nil
	}
	var skillPaths []string
	seenPaths := map[string]bool{}
	addSkills := func(dir string) {
		for _, sk := range adapterkit.ScanSkills(dir, "user", adapterkit.AllTrackModes) {
			p := filepath.Clean(sk.GetPath())
			key := codexPathKeyForOS(runtime.GOOS, p)
			if p != "" && !seenPaths[key] {
				seenPaths[key] = true
				skillPaths = append(skillPaths, p)
			}
		}
	}
	addSkills(filepath.Join(home, ".agents", "skills"))
	if includeCodexHome {
		addSkills(filepath.Join(codexHome, "skills"))
	}
	var env []string
	if len(skillPaths) > 0 {
		if raw, err := json.Marshal(skillPaths); err == nil {
			env = append(env, "VTL_CODEX_DISABLE_SKILL_PATHS="+string(raw))
		}
	}
	if includeCodexHome {
		if servers, err := codexMcpServers(filepath.Join(codexHome, "config.toml")); err == nil && len(servers) > 0 {
			var names []string
			for _, s := range servers {
				if n := strings.TrimSpace(s.GetName()); n != "" && n != "vantaloom" {
					names = append(names, n)
				}
			}
			if len(names) > 0 {
				if raw, err := json.Marshal(names); err == nil {
					env = append(env, "VTL_CODEX_DISABLE_MCP_NAMES="+string(raw))
				}
			}
		}
	}
	return env
}
