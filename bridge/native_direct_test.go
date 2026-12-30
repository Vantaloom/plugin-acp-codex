package bridge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
	"golang.org/x/net/websocket"
)

func TestDirectOptions(t *testing.T) {
	for _, host := range []string{"api.pirten.com", "free.pirten.com"} {
		d, err := NativeDirectConfig("https://"+host, `{"request_max_retries":0,"supports_websockets":false}`, true, map[string]string{"X-Audit": "private-value"})
		if err != nil {
			t.Fatal(err)
		}
		p := d.Config["model_providers"].(map[string]any)["OpenAI"].(map[string]any)
		if p["base_url"] != "https://"+host+"/v1" || p["model_catalog_url"] != "https://"+host+"/v1/models" || d.Config["experimental_realtime_ws_base_url"] != "wss://"+host+"/v1" || p["request_max_retries"] != 0 || p["stream_max_retries"] != 20 || p["supports_websockets"] != false || !d.NativeSearch(false) {
			t.Fatal("incorrect Pirten profile")
		}
		if p["env_key"] != directKeyEnv || len(d.Env) != 1 {
			t.Fatal("missing environment bindings")
		}
		raw, _ := json.Marshal(d.Config)
		if strings.Contains(string(raw), "private-value") {
			t.Fatal("header value in config")
		}
	}
	for _, url := range []string{"https://free.pirten.com.example.org", "http://api.pirten.com", "https://pirten.com"} {
		d, err := NativeDirectConfig(url, "", false, nil)
		if err != nil || d.Pirten {
			t.Fatalf("wrong profile for %s", url)
		}
	}
	for _, bad := range []string{`{"web_search":false}`, `{"model_context_window":1,"model_auto_compact_token_limit":2}`, `{"model_catalog_url":"https://other.example/v1/models"}`, `{"experimental_realtime_ws_base_url":"ws://api.pirten.com/v1"}`, `{"stream_max_retries":-1}`, `{"env_key":"other"}`} {
		if _, err := NativeDirectConfig("https://api.pirten.com", bad, true, nil); err == nil {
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
	frames := make(chan string, 8)
	ws := websocket.Server{Handler: func(conn *websocket.Conn) {
		defer conn.Close()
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
			if frame["generate"] != false {
				reasoning, _ := frame["reasoning"].(map[string]any)
				if reasoning["effort"] != "max" {
					t.Errorf("on-wire effort = %v", reasoning["effort"])
				}
				frames <- fmt.Sprint(frame["model"])
			}
			id := fmt.Sprintf("response-%d", i)
			for _, state := range []string{"created", "completed"} {
				if err := websocket.JSON.Send(conn, map[string]any{"type": "response." + state, "response": map[string]any{"id": id, "status": state, "output": []any{}}}); err != nil {
					return
				}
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
	opts := Options{DirectTrack: true, DirectAPIKey: "loopback-only", DirectHeadersJSON: `{"X-Direct-Test":"present"}`, DirectOptionsJSON: `{"supports_websockets":true,"responses_websockets_v2":true,"model_reasoning_effort":"max","request_max_retries":0,"stream_max_retries":0}`}
	d, err := NativeDirectConfig("https://free.pirten.com", opts.DirectOptionsJSON, true, map[string]string{"X-Direct-Test": "present"})
	if err != nil {
		t.Fatal(err)
	}
	// Redirect every URL to this test's loopback server before starting Codex.
	p := d.Config["model_providers"].(map[string]any)["OpenAI"].(map[string]any)
	p["base_url"] = up.URL
	p["model_catalog_url"] = up.URL + "/models"
	d.Config["experimental_realtime_ws_base_url"] = "ws" + strings.TrimPrefix(up.URL, "http")
	cfg, err := toml.Marshal(d.Config)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfg), "pirten.com") {
		t.Fatal("fixture must be offline")
	}
	h := startRealCodex(t, realOptions{upstream: up, model: "gpt-6.3-astra", bridge: opts, config: string(cfg)})
	h.mustPrompt("r1", "local transport fixture")
	select {
	case got := <-frames:
		if got != "gpt-6.3-astra" {
			t.Errorf("model=%s", got)
		}
	default:
		t.Fatal("no WebSocket inference frame")
	}
}
