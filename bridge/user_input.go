package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// Codex asks the user through its native `request_user_input` tool: the app-server sends the server request
// `item/tool/requestUserInput`. The bridge shows it as an ACP `elicitation/create` form — the same question card as
// Vantaloom's `ask_user` — and answers `{answers: {<question id>: {answers: [...]}}}`; skipping answers nothing.
// A non-blocking question (autoResolutionMs) keeps its time limit.
//
// User interjections reach Codex the way its own TUI steers a running turn: after each finished tool item the bridge
// takes the host inbox (`_vantaloom/inbox/take`, moment "step") and sends what arrived with `turn/steer`.

type codexUserInputQuestion struct {
	ID       string `json:"id"`
	Header   string `json:"header"`
	Question string `json:"question"`
	IsOther  bool   `json:"isOther"`
	Options  []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

type codexUserInputParams struct {
	ThreadID         string                   `json:"threadId"`
	Questions        []codexUserInputQuestion `json:"questions"`
	IsBlocking       bool                     `json:"isBlocking"`
	AutoResolutionMs *int64                   `json:"autoResolutionMs"`
}

type elicitedAnswer struct {
	ID       string   `json:"id"`
	Selected []string `json:"selected"`
	Custom   string   `json:"custom"`
}

// userInputElicitation turns Codex's questions into the form the client shows.
func userInputElicitation(sessionID string, p codexUserInputParams) (acp.ElicitationCreateParams, error) {
	if len(p.Questions) == 0 {
		return acp.ElicitationCreateParams{}, fmt.Errorf("request_user_input has no questions")
	}
	type option struct {
		Label       string `json:"label"`
		Description string `json:"description,omitempty"`
	}
	type question struct {
		ID          string   `json:"id"`
		Question    string   `json:"question"`
		Header      string   `json:"header,omitempty"`
		Options     []option `json:"options,omitempty"`
		AllowCustom bool     `json:"allowCustom"`
	}
	questions := make([]question, 0, len(p.Questions))
	props := map[string]any{}
	for i, q := range p.Questions {
		text := strings.TrimSpace(q.Question)
		if text == "" {
			return acp.ElicitationCreateParams{}, fmt.Errorf("request_user_input question %d is empty", i+1)
		}
		id := strings.TrimSpace(q.ID)
		if id == "" {
			return acp.ElicitationCreateParams{}, fmt.Errorf("request_user_input question %d has no id", i+1)
		}
		out := question{ID: id, Question: text, Header: strings.TrimSpace(q.Header), AllowCustom: q.IsOther || len(q.Options) == 0}
		var labels []string
		for _, o := range q.Options {
			if l := strings.TrimSpace(o.Label); l != "" {
				out.Options = append(out.Options, option{Label: l, Description: strings.TrimSpace(o.Description)})
				labels = append(labels, l)
			}
		}
		if len(labels) == 0 {
			out.AllowCustom = true
		}
		questions = append(questions, out)
		if len(labels) > 0 && !out.AllowCustom {
			props[id] = map[string]any{"type": "string", "title": text, "enum": labels}
		} else {
			props[id] = map[string]any{"type": "string", "title": text}
		}
	}
	schema, _ := json.Marshal(map[string]any{"type": "object", "properties": props})
	meta := map[string]any{"vantaloom/questions": questions}
	if !p.IsBlocking && p.AutoResolutionMs != nil && *p.AutoResolutionMs > 0 {
		meta["vantaloom/timeoutSeconds"] = max(10, *p.AutoResolutionMs/1000)
	}
	message := questions[0].Question
	if len(questions) > 1 {
		message = fmt.Sprintf("%d questions", len(questions))
	}
	return acp.ElicitationCreateParams{SessionID: sessionID, Mode: "form", Message: message, RequestedSchema: schema, Meta: meta}, nil
}

// userInputResponse maps the user's reaction to Codex's ToolRequestUserInputResponse.
func userInputResponse(res acp.ElicitationCreateResult) map[string]any {
	answers := map[string]any{}
	if res.Action == "accept" {
		var content struct {
			Answers []elicitedAnswer `json:"answers"`
		}
		_ = json.Unmarshal(res.Content, &content)
		for _, a := range content.Answers {
			var parts []string
			for _, s := range a.Selected {
				if s = strings.TrimSpace(s); s != "" {
					parts = append(parts, s)
				}
			}
			if c := strings.TrimSpace(a.Custom); c != "" {
				parts = append(parts, c)
			}
			if len(parts) > 0 && strings.TrimSpace(a.ID) != "" {
				answers[a.ID] = map[string]any{"answers": parts}
			}
		}
	}
	return map[string]any{"answers": answers}
}

func (b *Bridge) registerUserInput() {
	b.codexPeer.Handle("item/tool/requestUserInput", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p codexUserInputParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		if !b.clientForms.Load() {
			return userInputResponse(acp.ElicitationCreateResult{Action: "decline"}), nil
		}
		params, err := userInputElicitation(b.acpSessionFor(p.ThreadID), p)
		if err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		var res acp.ElicitationCreateResult
		if err := b.acpPeer.Call(ctx, acp.MethodElicitationCreate, params, &res); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "ask the user: " + err.Error()}
		}
		return userInputResponse(res), nil
	})
}

// codexToolItemTypes: thread items that end a tool step (the model samples again afterwards).
var codexToolItemTypes = map[string]bool{
	"commandExecution":    true,
	"fileChange":          true,
	"mcpToolCall":         true,
	"dynamicToolCall":     true,
	"webSearch":           true,
	"imageView":           true,
	"collabAgentToolCall": true,
	"sleep":               true,
	"imageGeneration":     true,
}

// steerInboxAfterItem hands what the user sent meanwhile to the running turn (see the file comment).
func (b *Bridge) steerInboxAfterItem(threadID string) {
	if !b.clientInbox.Load() || b.codexPeer == nil {
		return
	}
	sess := b.lookupSession(threadID)
	if sess == nil {
		return // sub-agent threads are not the user's conversation
	}
	release := sess.queueSteer()
	defer release()
	sess.mu.Lock()
	turnID := ""
	if sess.activeTurn != nil {
		turnID = sess.activeTurn.turnID
	}
	sess.mu.Unlock()
	if turnID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var res acp.InboxTakeResult
	if err := b.acpPeer.Call(ctx, acp.MethodVantaloomInboxTake, acp.InboxTakeParams{SessionID: threadID, Moment: "step"}, &res); err != nil {
		fmt.Fprintf(os.Stderr, "[codex] inbox take failed: %v\n", err)
		return
	}
	text := strings.TrimSpace(res.Text)
	if text == "" {
		return
	}
	if err := b.codexPeer.Call(ctx, "turn/steer", map[string]any{
		"threadId":            threadID,
		"clientUserMessageId": res.TakeID,
		"expectedTurnId":      turnID,
		"input":               []map[string]any{{"type": "text", "text": text}},
	}, nil); err != nil {
		var refused *acp.RPCError
		if errors.As(err, &refused) && (refused.Code == acp.CodeInvalidParams || refused.Code == acp.CodeResourceNotFound) {
			b.returnInboxTake(threadID, res.TakeID, "turn/steer refused")
		} else {
			fmt.Fprintln(os.Stderr, "[codex] steer acknowledgement unknown; retaining original event")
		}
	}
}

// returnInboxTake hands a take Codex could not be given back to the host (acp.MethodVantaloomInboxReturn).
func (b *Bridge) returnInboxTake(threadID, takeID, reason string) {
	if strings.TrimSpace(takeID) == "" {
		fmt.Fprintf(os.Stderr, "[codex] the host did not name the take; it cannot be put back\n")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.acpPeer.Call(ctx, acp.MethodVantaloomInboxReturn, acp.InboxReturnParams{SessionID: threadID, TakeID: takeID, Reason: reason}, nil); err != nil {
		fmt.Fprintf(os.Stderr, "[codex] returning the undelivered interjection failed: %v\n", err)
	}
}

// Reserve a position under the session lock, then wait without holding it.
// Release after acceptance, not after turn completion.
func (s *bridgedSession) queueSteer() func() {
	next := make(chan struct{})
	s.mu.Lock()
	prev := s.steerTail
	s.steerTail = next
	s.mu.Unlock()
	if prev != nil {
		<-prev
	}
	return func() { close(next) }
}
