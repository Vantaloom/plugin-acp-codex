package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// TestHelperDyingCodex is an app-server that answers `initialize` and exits when told to go on.
func TestHelperDyingCodex(*testing.T) {
	if os.Getenv("VTL_TEST_DYING_CODEX") != "1" {
		return
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(in.Bytes(), &msg)
		switch msg.Method {
		case "initialize":
			fmt.Printf("{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{}}\n", msg.ID)
		case "initialized":
			os.Exit(3)
		}
	}
	os.Exit(0)
}

// A bridge whose Codex is gone ends too: the host starts another one with the conversation instead of asking this one
// for turns it cannot run any more.
func TestTheBridgeEndsWithItsCodex(t *testing.T) {
	t.Setenv("VTL_TEST_DYING_CODEX", "1")
	t.Setenv("VTL_CODEX_PREFIX_ARGS", `["-test.run=^TestHelperDyingCodex$","--"]`)
	inR, inW := io.Pipe()
	defer inW.Close()
	b := New(inR, io.Discard, Options{CodexExecutablePath: os.Args[0]})
	defer b.Close()
	served := make(chan error, 1)
	go func() { served <- b.ServeACP(context.Background()) }()
	if err := b.ensureCodexAppServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-served:
		if err == nil {
			t.Fatal("it says the host hung up")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the bridge goes on without its Codex")
	}
}

// Killed in the middle of a turn: the turn ends with an error, and then the bridge.
func TestRealCodexKilledInATurn(t *testing.T) {
	up := newScriptedUpstream(t, map[string][]upstreamStep{"kill": {{Wait: 20 * time.Second}}})
	h := startRealCodex(t, realOptions{upstream: up})
	time.AfterFunc(2*time.Second, func() { _ = h.bridge.codexMP.KillTree() })
	err := h.prompt("r-1", "script:kill")
	if err == nil || !strings.Contains(err.Error(), "exited unexpectedly") {
		t.Fatalf("the turn: %v", err)
	}
	select {
	case <-h.served:
	case <-time.After(10 * time.Second):
		t.Fatal("the bridge goes on without its Codex")
	}
}
