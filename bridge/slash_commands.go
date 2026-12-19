package bridge

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// codexBridgeCommands are the slash commands this bridge services itself: Codex's app-server does not interpret
// "/x" prompt text, so only what the bridge implements is announced (an exact "/compact" runs thread/compact/start;
// "/plan <task>" runs the turn in Codex's Plan collaboration mode, see plan_turn.go).
var codexBridgeCommands = []acp.AvailableCommand{
	{Name: "compact", Description: "压缩上下文：之前的对话换成一份摘要"},
	acp.PlanTurnCommand(),
}

// Codex skills are announced as commands too, under their own names. Picking one sends "/name args"; the bridge
// turns it into what Codex's own composer sends for a picked skill: the text with a "$name" mention plus a structured
// `{type: "skill", name, path}` input (Codex then loads that SKILL.md for the turn).

type codexSkill struct {
	Name             string `json:"name"`
	Description      string `json:"description"`
	ShortDescription string `json:"shortDescription"`
	Path             string `json:"path"`
	Scope            string `json:"scope"`
	Enabled          bool   `json:"enabled"`
}

// listCodexSkills asks the app-server which skills apply to the folder.
func (b *Bridge) listCodexSkills(ctx context.Context, cwd string) ([]codexSkill, error) {
	params := map[string]any{}
	if strings.TrimSpace(cwd) != "" {
		params["cwds"] = []string{cwd}
	}
	var res struct {
		Data []struct {
			Skills []codexSkill `json:"skills"`
		} `json:"data"`
	}
	cctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	if err := b.codexPeer.Call(cctx, "skills/list", params, &res); err != nil {
		return nil, err
	}
	var out []codexSkill
	for _, entry := range res.Data {
		out = append(out, entry.Skills...)
	}
	return out, nil
}

var commandNameRe = regexp.MustCompile(`^[A-Za-z][\w:.-]*$`)

// announceCommands lists the session's skills and announces them after the bridge's own commands. A skill named like
// a bridge command, a disabled one, or one whose name cannot be a "/name" command is left out. When the skills cannot
// be listed only the bridge's commands are announced.
func (b *Bridge) announceCommands(ctx context.Context, sess *bridgedSession) {
	commands := append([]acp.AvailableCommand(nil), codexBridgeCommands...)
	skillPaths := map[string]string{}
	if skills, err := b.listCodexSkills(ctx, sess.cwd); err == nil {
		for _, sk := range skills {
			name := strings.TrimSpace(sk.Name)
			if !sk.Enabled || !commandNameRe.MatchString(name) || strings.TrimSpace(sk.Path) == "" {
				continue
			}
			before := len(commands)
			commands = acp.WithCommand(commands, acp.AvailableCommand{
				Name:        name,
				Description: strings.TrimSpace(firstNonBlank(sk.ShortDescription, sk.Description)),
			})
			if len(commands) > before {
				skillPaths[strings.ToLower(name)] = sk.Path
			}
		}
	}
	sess.mu.Lock()
	sess.skillPaths = skillPaths
	sess.mu.Unlock()
	b.emitACPUpdate(sess.threadID, acp.AvailableCommandsUpdate(commands))
}

// onSkillsChanged re-announces every session's commands when Codex reports its skill files changed.
func (b *Bridge) onSkillsChanged(_ context.Context, _ json.RawMessage) {
	b.mu.RLock()
	sessions := make([]*bridgedSession, 0, len(b.sessions))
	for _, s := range b.sessions {
		sessions = append(sessions, s)
	}
	b.mu.RUnlock()
	go func() {
		for _, s := range sessions {
			b.announceCommands(context.Background(), s)
		}
	}()
}

var skillHead = regexp.MustCompile(`^/([A-Za-z][\w:.-]*)(\s|$)`)

// withSkillInput rewrites a prompt that starts with "/<skill>" into Codex's skill form; other prompts pass untouched.
func (sess *bridgedSession) withSkillInput(inputs []map[string]any) []map[string]any {
	if len(inputs) == 0 || inputs[0]["type"] != "text" {
		return inputs
	}
	text, _ := inputs[0]["text"].(string)
	m := skillHead.FindStringSubmatch(text)
	if m == nil {
		return inputs
	}
	sess.mu.Lock()
	path := sess.skillPaths[strings.ToLower(m[1])]
	sess.mu.Unlock()
	if path == "" {
		return inputs
	}
	out := append([]map[string]any(nil), inputs...)
	out[0] = map[string]any{"type": "text", "text": "$" + text[1:]}
	return append(out, map[string]any{"type": "skill", "name": m[1], "path": path})
}

func firstNonBlank(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
