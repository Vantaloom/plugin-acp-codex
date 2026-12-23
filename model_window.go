package main

import (
	"strings"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
)

// Context windows of gateway models. Codex knows none of these models and takes them all for its default window
// (codexFallbackContextWindow): with a smaller one it would run into the upstream's limit before it ever compacts. (A larger
// one it cuts down to that default, and compacts early.) The window goes into the thread's config and holds for the
// whole thread, so another model needs a new one.

// startModelWindow is the window of the model the launch starts on; 0 = the gateway does not know it.
func startModelWindow(req *acphostv1.PrepareLaunchRequest) uint64 {
	start := strings.TrimSpace(req.GetModelId())
	for _, m := range req.GetConversationModels() {
		if strings.EqualFold(strings.TrimSpace(m.GetId()), start) {
			return m.GetContextWindow()
		}
	}
	return 0
}

func knowsAnyWindow(models []*acphostv1.SubagentModelInfo) bool {
	for _, m := range models {
		if m.GetContextWindow() > 0 {
			return true
		}
	}
	return false
}
