package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// L75: only the official subscription keeps Codex's own auto mode (on-request) (「有的全用他们的」); the gateway and direct
// tracks use the host's (JEV + auto approval).
func TestCodexNativeAutoModeOnlyOnTheOfficialSubscription(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "codex.exe")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := adapterkit.NewHandler(codexAdapterSpec())
	for track, want := range map[acphostv1.AgentTrackMode]bool{
		acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION: true,
		acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY:        false,
		acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT:       false,
	} {
		res, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
			TrackMode: track, RuntimeDataDir: t.TempDir(), DirectBaseUrl: "https://relay.example.com/v1",
			GatewayBaseUrl: "http://127.0.0.1:1/v3/llm-proxy",
			UserOverride:   &acphostv1.RuntimeOverrideConfig{ExecutablePath: bin},
		}))
		if err != nil {
			t.Fatalf("%v: %v", track, err)
		}
		if got := res.Msg.GetPlan().GetAgentNativeAutoMode(); got != want {
			t.Fatalf("%v: agent_native_auto_mode = %v", track, got)
		}
	}
}
