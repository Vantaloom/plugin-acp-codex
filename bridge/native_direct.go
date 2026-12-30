package bridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
	"vantaloom.dev/sdk/go/llmwire"
)

// DirectOptionsEnv travels with the agent override. Only public settings belong
// here. Credentials and header values never enter thread config or command lines.
const DirectOptionsEnv = "VTL_CODEX_DIRECT_OPTIONS"
const directKeyEnv = "VTL_DIRECT_UPSTREAM_KEY"

type DirectConfig struct {
	Config map[string]any
	Env    []string
	Pirten bool
}

func (d *DirectConfig) Apply(cfg map[string]any) {
	for k, v := range d.Config {
		if k == "features" {
			if features, ok := cfg[k].(map[string]any); ok {
				maps.Copy(features, v.(map[string]any))
				continue
			}
		}
		cfg[k] = v
	}
}

func (d *DirectConfig) NativeSearch(fallback bool) bool {
	if d == nil {
		return fallback
	}
	if mode, ok := d.Config["web_search"].(string); ok {
		return mode != "disabled"
	}
	return fallback
}

func (d *DirectConfig) Model() string {
	model, _ := d.Config["model"].(string)
	return model
}

// Only the two HTTPS origins use Pirten defaults. In particular a path,
// subdomain, redirect or provider name must never select a different host.
func IsPirten(rawURL string) bool {
	u, err := url.Parse(llmwire.NormalizeCLIBaseURL(rawURL, llmwire.CLIURLVersioned))
	return err == nil && u.User == nil && u.Scheme == "https" && u.RawQuery == "" && !isChatCompletionsAddress(rawURL) &&
		(strings.EqualFold(u.Host, "api.pirten.com") || strings.EqualFold(u.Host, "free.pirten.com"))
}

func checkAuxiliaryURL(base *url.URL, raw string, realtime bool) error {
	u, err := url.Parse(raw)
	scheme := base.Scheme
	if realtime {
		scheme = strings.Replace(scheme, "http", "ws", 1)
	}
	if err != nil || u.Scheme != scheme || !strings.EqualFold(u.Host, base.Host) || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return errors.New("地址必须与直连端点同主机、同端口，协议为 " + scheme + "，且不含用户信息、查询参数或片段")
	}
	return nil
}

// NativeDirectConfig lets Codex own Responses, including WebSockets, compact,
// discovery, retries and the native request headers. Only explicit Chat URLs
// need the Responses-to-Chat translator.
func NativeDirectConfig(rawURL, options string, hasKey bool, headers map[string]string) (*DirectConfig, error) {
	if isChatCompletionsAddress(rawURL) {
		return nil, nil
	}
	base := llmwire.NormalizeCLIBaseURL(rawURL, llmwire.CLIURLVersioned)
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("Codex 直连需要有效的 HTTP 或 HTTPS 地址")
	}
	providerID := "vantaloom_direct"
	provider := map[string]any{
		"name": "Codex Dedicated Direct", "base_url": base, "wire_api": "responses",
		"requires_openai_auth": false, "supports_websockets": false,
		"request_max_retries": 2, "stream_max_retries": 2,
	}
	if hasKey {
		provider["env_key"] = directKeyEnv
	}
	features := map[string]any{}
	cfg := map[string]any{}
	d := &DirectConfig{Config: cfg, Pirten: IsPirten(rawURL)}
	defaults := map[string]string{}
	if d.Pirten {
		providerID = "OpenAI"
		provider["name"] = providerID
		provider["supports_websockets"] = true
		provider["model_catalog_url"] = base + "/models"
		provider["request_max_retries"] = 16
		provider["stream_max_retries"] = 20
		defaults["X-Openai-Actor-Authorization"] = "local-image-extension"
		cfg["model"] = "gpt-6.3-astra"
		cfg["review_model"] = cfg["model"]
		cfg["web_search"] = "live"
		cfg["experimental_realtime_ws_base_url"] = "wss" + strings.TrimPrefix(base, "https")
		cfg["model_reasoning_effort"] = "max"
		cfg["model_context_window"] = 400000
		cfg["model_auto_compact_token_limit"] = 360000
		cfg[codexSandboxWorkspaceWriteKey] = map[string]any{"network_access": true}
		for _, k := range []string{"api_key_model_discovery", "image_generation", "responses_websockets_v2", "goals"} {
			features[k] = true
		}
	}
	cfg["model_provider"] = providerID
	cfg["model_providers"] = map[string]any{providerID: provider}
	var overrides map[string]any
	if options != "" && json.Unmarshal([]byte(options), &overrides) != nil {
		return nil, errors.New("Codex 直连高级选项格式错误")
	}
	for k, v := range overrides {
		value, isString := v.(string)
		flag, isBool := v.(bool)
		num, isNumber := v.(float64)
		switch k {
		case "network_access":
			if !isBool {
				return nil, errors.New("Codex network_access 需要布尔值")
			}
			cfg[codexSandboxWorkspaceWriteKey] = map[string]any{"network_access": flag}
		case "model", "review_model", "model_reasoning_effort", "web_search", "model_reasoning_summary", "model_verbosity":
			if !isString || strings.TrimSpace(value) == "" {
				return nil, fmt.Errorf("Codex %s 不能为空", k)
			}
			cfg[k] = strings.TrimSpace(value)
		case "experimental_realtime_ws_base_url", "model_catalog_url":
			if !isString {
				return nil, fmt.Errorf("Codex %s 地址格式错误", k)
			}
			realtime := k == "experimental_realtime_ws_base_url"
			if err := checkAuxiliaryURL(u, value, realtime); err != nil {
				return nil, fmt.Errorf("Codex %s: %w", k, err)
			}
			if realtime {
				cfg[k] = value
			} else {
				provider[k] = value
			}
		case "supports_websockets", "supports_standalone_web_search", "api_key_model_discovery", "image_generation", "responses_websockets_v2", "goals":
			if !isBool {
				return nil, fmt.Errorf("Codex %s 需要布尔值", k)
			}
			if strings.HasPrefix(k, "supports_") {
				provider[k] = flag
			} else {
				features[k] = flag
			}
		case "model_context_window", "model_auto_compact_token_limit", "request_max_retries", "stream_max_retries", "stream_idle_timeout_ms", "websocket_connect_timeout_ms":
			if !isNumber || num < 0 || num > 2147483647 || num != float64(int(num)) || (num == 0 && !strings.HasSuffix(k, "_retries")) {
				return nil, fmt.Errorf("Codex %s 的整数范围无效", k)
			}
			if strings.HasPrefix(k, "model_") {
				cfg[k] = int(num)
			} else {
				provider[k] = int(num)
			}
		default:
			return nil, fmt.Errorf("Codex 不支持高级选项 %q", k)
		}
	}
	if len(features) > 0 {
		cfg["features"] = features
	}
	if limit, _ := cfg["model_auto_compact_token_limit"].(int); limit > 0 {
		if window, _ := cfg["model_context_window"].(int); window > 0 && limit > window {
			return nil, errors.New("Codex 自动压缩阈值不能超过上下文窗口")
		}
	}
	envHeaders := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(headers)) {
		name := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(headers[k]) || envHeaders[name] != "" {
			return nil, errors.New("Codex 直连的请求头无效或重复")
		}
		delete(defaults, name)
		envName := fmt.Sprintf("VTL_CODEX_HEADER_SECRET_%d", len(envHeaders))
		envHeaders[name] = envName
		d.Env = append(d.Env, envName+"="+headers[k])
	}
	if len(defaults) > 0 {
		provider["http_headers"] = defaults
	}
	if len(envHeaders) > 0 {
		provider["env_http_headers"] = envHeaders
	}
	return d, nil
}
