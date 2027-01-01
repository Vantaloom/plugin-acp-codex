package bridge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
	"golang.org/x/net/websocket"
)

func TestDirectOptions(t *testing.T) {
	for _, host := range []string{"api.example.org", "other.example.org"} {
		d, err := NativeDirectConfig("https://"+host, "", false, nil)
		if err != nil {
			t.Fatal(err)
		}
		p := d.Config["model_providers"].(map[string]any)["vantaloom_direct"].(map[string]any)
		if len(d.Config) != 2 || p["base_url"] != "https://"+host+"/v1" || p["supports_websockets"] != false || p["http_headers"] != nil || !d.NativeSearch() {
			t.Fatal("unexpected endpoint-specific override")
		}
	}
	d, err := NativeDirectConfig("https://api.example.org", `{"model_provider":"Example","request_max_retries":0,"supports_websockets":true,"web_search":"live"}`, true, map[string]string{"X-Audit": "private-value"})
	if err != nil {
		t.Fatal(err)
	}
	p := d.Config["model_providers"].(map[string]any)["Example"].(map[string]any)
	if p["env_key"] != directKeyEnv || len(d.Env) != 1 || p["request_max_retries"] != 0 || p["supports_websockets"] != true || !d.NativeSearch() {
		t.Fatal("manual configuration not applied")
	}
	raw, _ := json.Marshal(d.Config)
	if strings.Contains(string(raw), "private-value") {
		t.Fatal("header value in config")
	}
	for _, bad := range []string{
		`{"web_search":false}`,
		`{"web_search":"foo"}`,
		`{"model_reasoning_effort":"invalid"}`,
		`{"model_context_window":1,"model_auto_compact_token_limit":2}`,
		`{"model_catalog_url":"https://other.example/v1/models"}`,
		`{"experimental_realtime_ws_base_url":"ws://api.example.org/v1"}`,
		`{"stream_max_retries":-1}`,
		`{"env_key":"other"}`,
	} {
		if _, err := NativeDirectConfig("https://api.example.org", bad, true, nil); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if d, err := NativeDirectConfig("https://example.org/v1/chat/completions", "", true, nil); d != nil || err != nil {
		t.Fatal("legacy Chat endpoint did not use translator")
	}
}

// Run the installed Codex against loopback only. Exercise both the upgrade and
// authenticated response.create frame, not just a config or an HTTP fallback.
func TestRealCodexNativeWebSocket(t *testing.T) {
	type inference struct {
		id, previous, warmup, model, input string
		connection                         int32
	}
	frames := make(chan inference, 8)
	var connections atomic.Int32
	ws := websocket.Server{Handler: func(conn *websocket.Conn) {
		defer conn.Close()
		connection := connections.Add(1)
		requests := 0
		var warmup string
		conn.SetDeadline(time.Now().Add(15 * time.Second))
		req := conn.Request()
		if req.Header.Get("X-Direct-Test") != "present" || req.Header.Get("Authorization") != "Bearer loopback-only" {
			t.Error("Codex did not send configured headers")
		}
		for i := 0; ; i++ {
			var frame map[string]any
			if err := websocket.JSON.Receive(conn, &frame); err != nil {
				return
			}
			if frame["type"] != "response.create" {
				t.Errorf("unexpected frame: %v", frame["type"])
				return
			}
			id := fmt.Sprintf("response-%d-%d", connection, i)
			if frame["generate"] != false {
				reasoning, _ := frame["reasoning"].(map[string]any)
				if reasoning["effort"] != "max" {
					t.Errorf("on-wire effort = %v", reasoning["effort"])
				}
				requests++
				previous, _ := frame["previous_response_id"].(string)
				frames <- inference{
					id: id, previous: previous, warmup: warmup, connection: connection,
					model: fmt.Sprint(frame["model"]), input: fmt.Sprint(frame["input"]),
				}
			} else {
				warmup = id
			}
			for _, state := range []string{"created", "completed"} {
				if err := websocket.JSON.Send(conn, map[string]any{"type": "response." + state, "response": map[string]any{"id": id, "status": state, "output": []any{}}}); err != nil {
					return
				}
			}
			if requests == 2 {
				return
			}
		}
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"models":[],"data":[]}`)
			return
		}
		if r.URL.Path != "/v1/responses" || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "expected upgrade", 400)
			return
		}
		ws.ServeHTTP(w, r)
	}))
	defer server.Close()
	up := &scriptedUpstream{URL: server.URL + "/v1"}
	opts := Options{DirectTrack: true, DirectAPIKey: "loopback-only", DirectHeadersJSON: `{"X-Direct-Test":"present"}`, DirectOptionsJSON: `{"model_provider":"OpenAI","supports_websockets":true,"responses_websockets_v2":true,"model_reasoning_effort":"max","request_max_retries":0,"stream_max_retries":0}`}
	d, err := NativeDirectConfig(up.URL, opts.DirectOptionsJSON, true, map[string]string{"X-Direct-Test": "present"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := toml.Marshal(d.Config)
	if err != nil {
		t.Fatal(err)
	}
	h := startRealCodex(t, realOptions{upstream: up, model: "gpt-5.5", bridge: opts, config: string(cfg)})
	h.mustPrompt("r1", "local transport fixture")
	nextFrame := func() inference {
		t.Helper()
		select {
		case frame := <-frames:
			return frame
		default:
			t.Fatal("no WebSocket inference frame")
			return inference{}
		}
	}
	first := nextFrame()
	// A new connection can refer to its own generate:false warm-up.
	if (first.previous != "" && first.previous != first.warmup) || !strings.Contains(first.input, "local transport fixture") {
		t.Fatalf("first request did not send full input: previous=%s", first.previous)
	}
	h.mustPrompt("r2", "followup fixture")
	second := nextFrame()
	if first.model != "gpt-5.5" || second.connection != first.connection || second.previous != first.id ||
		strings.Contains(second.input, "local transport fixture") || !strings.Contains(second.input, "followup fixture") {
		t.Errorf("second request did not use an incremental continuation: model=%s first=%s previous=%s", first.model, first.id, second.previous)
	}
	h.mustPrompt("r3", "reconnected fixture")
	third := nextFrame()
	if third.connection == second.connection || (third.previous != "" && third.previous != third.warmup) ||
		!strings.Contains(third.input, "local transport fixture") ||
		!strings.Contains(third.input, "followup fixture") || !strings.Contains(third.input, "reconnected fixture") {
		t.Errorf("reconnected request did not replay full history: previous=%s", third.previous)
	}
}
