package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// A danger reflection on a sub-agent's call: an ephemeral fork of the sub-agent's thread is asked the question. As with
// thread/sample, one response of the model is the answer, and nothing it wants to do happens: the fork has no shell, no
// sub-agents, none of Vantaloom's tools and a read-only sandbox without approvals, and its turn is stopped after that
// response (or at the first tool it starts). None of it is part of the conversation.

type reflectionFork struct {
	mu         sync.Mutex
	text       []string
	usage      threadSampleResponse
	compacting bool // the response it waits for is a compaction's
	ended      bool
	done       chan error // one answer: nil, or why there is none
}

func (f *reflectionFork) end(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.ended {
		f.ended = true
		f.done <- err
	}
}

// forkConfig is what a reflection's fork needs of its thread's config: a fork inherits none of it.
func forkConfig(thread map[string]any) map[string]any {
	cfg := map[string]any{
		"features":   map[string]any{"shell_tool": false},
		"agents":     map[string]any{"enabled": false},
		"web_search": "disabled",
	}
	for _, k := range []string{"model_provider", "model_providers", codexWindowsSandboxConfigKey, "skills"} {
		if v, ok := thread[k]; ok {
			cfg[k] = v
		}
	}
	return cfg
}

func (b *Bridge) askFork(ctx context.Context, sess *bridgedSession, threadID, question string) (threadSampleResponse, error) {
	params := map[string]any{
		"threadId":       threadID,
		"ephemeral":      true,
		"excludeTurns":   true,
		"approvalPolicy": "never",
		"sandbox":        "read-only",
		"config":         sess.forkConfig,
	}
	if p, _ := sess.forkConfig["model_provider"].(string); p != "" {
		params["modelProvider"] = p
	}
	sess.mu.Lock()
	model := sess.modelID
	sess.mu.Unlock()
	if sa := b.subagentOf(threadID); sa != nil && sa.model != "" {
		model = sa.model
	}
	if model != "" && model != "default" {
		params["model"] = model
	}
	var started struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := b.codexPeer.Call(ctx, "thread/fork", params, &started); err != nil {
		return threadSampleResponse{}, fmt.Errorf("分叉子代理的线程失败：%w", err)
	}
	id := started.Thread.ID
	f := &reflectionFork{done: make(chan error, 1)}
	b.mu.Lock()
	if b.forks == nil {
		b.forks = map[string]*reflectionFork{}
	}
	b.forks[id] = f
	b.mu.Unlock()
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := b.codexPeer.Call(cctx, "thread/unsubscribe", map[string]any{"threadId": id}, nil); err != nil {
			fmt.Fprintf(os.Stderr, "[codex] letting go of a reflection's fork failed: %v\n", err)
		}
		b.mu.Lock()
		delete(b.forks, id)
		b.mu.Unlock()
	}()

	var turn struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err := b.codexPeer.Call(ctx, "turn/start", map[string]any{
		"threadId":       id,
		"input":          []map[string]any{{"type": "text", "text": question}},
		"approvalPolicy": "never",
		"sandboxPolicy":  map[string]any{"type": "readOnly"},
	}, &turn); err != nil {
		return threadSampleResponse{}, err
	}
	var err error
	select {
	case err = <-f.done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = b.codexPeer.Call(cctx, "turn/interrupt", map[string]any{"threadId": id, "turnId": turn.Turn.ID}, nil) // fails when it is over already
	cancel()
	f.mu.Lock()
	defer f.mu.Unlock()
	res := f.usage
	if text := strings.Join(f.text, "\n"); text != "" {
		res.Text = &text
	}
	return res, err
}

func (b *Bridge) forkFor(threadID string) *reflectionFork {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.forks[threadID]
}

func (f *reflectionFork) onItem(completed bool, item map[string]any) {
	itemType, _ := item["type"].(string)
	if codexToolItemTypes[itemType] {
		f.end(nil)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch itemType {
	case "contextCompaction":
		f.compacting = !completed
	case "agentMessage":
		if text, _ := item["text"].(string); completed && text != "" {
			f.text = append(f.text, text)
		}
	}
}

// onUsage: Codex reports the usage after each response of the model.
func (f *reflectionFork) onUsage(in, cached, out uint64) {
	i, c, o := int64(in), int64(cached), int64(out)
	f.mu.Lock()
	compacting := f.compacting
	if !compacting {
		f.usage.InputTokens, f.usage.CachedInputTokens, f.usage.OutputTokens = &i, &c, &o
	}
	f.mu.Unlock()
	if !compacting {
		f.end(nil)
	}
}

func (f *reflectionFork) onTurnEnd(status, errMsg string) {
	if status == "completed" {
		f.end(nil)
		return
	}
	if errMsg == "" {
		errMsg = "这次提问没有完成（" + status + "）"
	}
	f.end(errors.New(errMsg))
}
