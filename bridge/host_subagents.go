package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/acp/sessiontools"
)

// With Codex's own tools stripped, its own sub-agents are switched off too: they would start without the shell and
// without Vantaloom's tools (dynamicTools stay with the thread they were given to), able to do nothing. The agent gets
// Vantaloom's instead: spawn_subagent and what goes with it, run by the host as conversations of their own, with the
// caller's folders and tools. A conversation that is itself such a sub-agent gets finish_subagent and send_message.

// SubagentModel is a model the user allows sub-agents to run on (session/new _meta.subagentModels).
type SubagentModel struct {
	ID            string   `json:"id"`
	Label         string   `json:"label,omitempty"`
	Efforts       []string `json:"efforts,omitempty"`
	DefaultEffort string   `json:"defaultEffort,omitempty"`
}

// SessionMetaSubagentModels is the session/new `_meta` key the adapter lists them under.
const SessionMetaSubagentModels = "subagentModels"

func subagentModelsOf(meta map[string]any) ([]SubagentModel, error) {
	v, ok := meta[SessionMetaSubagentModels]
	if !ok {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var models []SubagentModel
	if err := json.Unmarshal(raw, &models); err != nil {
		return nil, fmt.Errorf("read the sub-agent models: %w", err)
	}
	return models, nil
}

// hostSubagentTools are the host's sub-agent tools this session may use, and the same as dynamic tools for Codex.
func (b *Bridge) hostSubagentTools(models []SubagentModel) (map[string]bridgedMCPTool, []map[string]any, error) {
	provider := sessiontools.NewSubagentToolProvider(b.callHost, b.clientSubagents.Load, b.clientSubagentOf.Load, b.clientInbox.Load)
	tools := map[string]bridgedMCPTool{}
	var specs []map[string]any
	for _, spec := range provider.SessionTools() {
		if spec.Name == "spawn_subagent" {
			spec.Description += subagentModelsText(models)
		}
		var schema any
		if err := json.Unmarshal(spec.InputSchema, &schema); err != nil {
			return nil, nil, fmt.Errorf("schema of %s: %w", spec.Name, err)
		}
		tools[spec.Name] = bridgedMCPTool{
			Spec:     acp.ToolSpec{Name: spec.Name, Description: spec.Description, InputSchema: spec.InputSchema},
			CodexKey: spec.Name,
			ACPKind:  spec.ACPSeatKind,
			session:  &spec,
		}
		specs = append(specs, map[string]any{"type": "function", "name": spec.Name, "description": spec.Description, "inputSchema": schema})
	}
	return tools, specs, nil
}

func subagentModelsText(models []SubagentModel) string {
	if len(models) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n\nModels you may name in `model`, exactly as written (this list stands in for the notice):")
	for _, m := range models {
		sb.WriteString("\n- " + m.ID)
		if m.Label != "" && !strings.EqualFold(m.Label, m.ID) {
			sb.WriteString(" (" + m.Label + ")")
		}
		if len(m.Efforts) > 0 {
			sb.WriteString(" — effort: " + strings.Join(m.Efforts, ", "))
			if m.DefaultEffort != "" {
				sb.WriteString(" (default " + m.DefaultEffort + ")")
			}
		}
	}
	return sb.String()
}

func (b *Bridge) callHost(ctx context.Context, method string, params, out any) error {
	return b.acpPeer.Call(ctx, method, params, out)
}

// runTool runs a Vantaloom tool for a call of Codex's: one of the host's session tools, or an MCP tool.
func (b *Bridge) runTool(ctx context.Context, sessionID, callID string, bt bridgedMCPTool, argsJSON string) toolOutcome {
	if bt.session == nil {
		return b.invokeMCPTool(ctx, sessionID, callID, bt, argsJSON)
	}
	emit := func(update map[string]any) { b.emitACPUpdate(sessionID, update) }
	text, isErr, err := bt.session.Execute(sessiontools.WithToolCallID(ctx, callID), sessionID, json.RawMessage(argsJSON), emit)
	if err != nil {
		return failedTool(err.Error())
	}
	return toolOutcome{text: text, isError: isErr}
}

func mergeTools(into, from map[string]bridgedMCPTool) map[string]bridgedMCPTool {
	if into == nil {
		into = map[string]bridgedMCPTool{}
	}
	maps.Copy(into, from)
	return into
}
