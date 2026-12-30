package bridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
	"vantaloom.dev/sdk/go/llmwire"
)

// DirectOptionsEnv travels with the agent override. Only public settings belong
// here. Credentials and header values never enter thread config or command lines.
const DirectOptionsEnv = "VTL_CODEX_DIRECT_OPTIONS"

// FrozenOptionsEnv takes precedence, including an explicitly empty configuration ({}).
const FrozenOptionsEnv = "VTL_ACP_DIRECT_OPTIONS"
const directKeyEnv = "VTL_DIRECT_UPSTREAM_KEY"

type DirectConfig struct {
	Config        map[string]any
	Env           []string
	NetworkAccess *bool
}

// Keep the bridge's MCP tool settings when adding user-selected features.
func (d *DirectConfig) Apply(cfg map[string]any) {
	existing, _ := cfg["features"].(map[string]any)
	maps.Copy(cfg, d.Config)
	if features, ok := d.Config["features"].(map[string]any); ok && existing != nil {
		maps.Copy(existing, features)
		cfg["features"] = existing
	}
}

func (d *DirectConfig) NativeSearch() bool {
	return d != nil && d.Config["web_search"] != "disabled"
}

func (d *DirectConfig) Model() string {
	model, _ := d.Config["model"].(string)
	return model
}

var providerIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func validProviderID(id string) bool {
	return providerIDPattern.MatchString(id) && id != "openai" && id != "ollama" && id != "lmstudio"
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
	provider := map[string]any{
		"name":                 "Codex Dedicated Direct",
		"base_url":             base,
		"wire_api":             "responses",
		"requires_openai_auth": false,
		"supports_websockets":  false,
		"request_max_retries":  2,
		"stream_max_retries":   2,
	}
	if hasKey {
		provider["env_key"] = directKeyEnv
	}
	d := &DirectConfig{Config: make(map[string]any)}
	providerID := "vantaloom_direct"
	if options != "" {
		var opts directOptions
		decoder := json.NewDecoder(strings.NewReader(options))
		decoder.DisallowUnknownFields()
		if !json.Valid([]byte(options)) || strings.TrimSpace(options) == "null" {
			return nil, errors.New("Codex 直连高级选项格式错误")
		}
		if err := decoder.Decode(&opts); err != nil {
			return nil, fmt.Errorf("Codex 直连高级选项格式错误: %w", err)
		}
		if err := opts.validate(u); err != nil {
			return nil, err
		}
		if opts.ProviderID != "" {
			providerID = opts.ProviderID
			provider["name"] = providerID
		}
		d.applyOptions(opts, provider)
	}
	d.Config["model_provider"] = providerID
	d.Config["model_providers"] = map[string]any{providerID: provider}
	env, err := DirectHeaderEnv(provider, headers)
	if err != nil {
		return nil, err
	}
	d.Env = env
	return d, nil
}

// DirectHeaderEnv puts only environment variable names in the provider config.
// The launch plan and bridge must produce the same mapping across processes.
func DirectHeaderEnv(provider map[string]any, headers map[string]string) ([]string, error) {
	var env []string
	envHeaders := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(headers)) {
		name := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(headers[k]) || envHeaders[name] != "" {
			return nil, errors.New("Codex 直连的请求头无效或重复")
		}
		envName := fmt.Sprintf("VTL_CODEX_HEADER_SECRET_%d", len(envHeaders))
		envHeaders[name] = envName
		env = append(env, envName+"="+headers[k])
	}
	if len(envHeaders) > 0 {
		provider["env_http_headers"] = envHeaders
	}
	return env, nil
}

// Pointers distinguish a missing override from an explicit false or zero.
type directOptions struct {
	ProviderID       string `json:"model_provider"`
	Model            string `json:"model"`
	ReviewModel      string `json:"review_model"`
	ReasoningEffort  string `json:"model_reasoning_effort"`
	ReasoningSummary string `json:"model_reasoning_summary"`
	Verbosity        string `json:"model_verbosity"`
	WebSearch        string `json:"web_search"`
	ContextWindow    *int32 `json:"model_context_window"`
	CompactLimit     *int32 `json:"model_auto_compact_token_limit"`
	NetworkAccess    *bool  `json:"network_access"`

	CatalogURL       string `json:"model_catalog_url"`
	RealtimeURL      string `json:"experimental_realtime_ws_base_url"`
	WebSockets       *bool  `json:"supports_websockets"`
	StandaloneSearch *bool  `json:"supports_standalone_web_search"`
	ConnectTimeout   *int32 `json:"websocket_connect_timeout_ms"`
	IdleTimeout      *int32 `json:"stream_idle_timeout_ms"`
	RequestRetries   *int32 `json:"request_max_retries"`
	StreamRetries    *int32 `json:"stream_max_retries"`

	ModelDiscovery  *bool `json:"api_key_model_discovery"`
	ImageGeneration *bool `json:"image_generation"`
	WebSocketsV2    *bool `json:"responses_websockets_v2"`
	Goals           *bool `json:"goals"`
}

func (o directOptions) validate(base *url.URL) error {
	if o.ProviderID != "" && !validProviderID(o.ProviderID) {
		return errors.New("Codex 提供商 ID 仅支持字母、数字、下划线和连字符，且不能使用内置 ID")
	}
	if !slices.Contains([]string{"", "live", "cached", "indexed", "disabled"}, o.WebSearch) {
		return errors.New("Codex web_search 模式无效")
	}
	if !slices.Contains([]string{"", "none", "minimal", "low", "medium", "high", "xhigh", "max"}, o.ReasoningEffort) {
		return errors.New("Codex model_reasoning_effort 档位无效")
	}
	if !slices.Contains([]string{"", "auto", "concise", "detailed", "none"}, o.ReasoningSummary) {
		return errors.New("Codex model_reasoning_summary 模式无效")
	}
	if !slices.Contains([]string{"", "low", "medium", "high"}, o.Verbosity) {
		return errors.New("Codex model_verbosity 档位无效")
	}
	if o.CatalogURL != "" {
		if err := checkAuxiliaryURL(base, o.CatalogURL, false); err != nil {
			return fmt.Errorf("Codex model_catalog_url: %w", err)
		}
	}
	if o.RealtimeURL != "" {
		if err := checkAuxiliaryURL(base, o.RealtimeURL, true); err != nil {
			return fmt.Errorf("Codex experimental_realtime_ws_base_url: %w", err)
		}
	}
	for _, n := range []*int32{o.ContextWindow, o.CompactLimit, o.ConnectTimeout, o.IdleTimeout} {
		if n != nil && *n <= 0 {
			return errors.New("Codex 上下文窗口、自动压缩阈值和超时需要正整数")
		}
	}
	if o.CompactLimit != nil && o.ContextWindow != nil && *o.CompactLimit > *o.ContextWindow {
		return errors.New("Codex 自动压缩阈值不能超过上下文窗口")
	}
	if (o.RequestRetries != nil && *o.RequestRetries < 0) || (o.StreamRetries != nil && *o.StreamRetries < 0) {
		return errors.New("Codex 重试次数不能为负数")
	}
	return nil
}

func (d *DirectConfig) applyOptions(o directOptions, provider map[string]any) {
	for key, value := range map[string]string{
		"model":                             o.Model,
		"review_model":                      o.ReviewModel,
		"model_reasoning_effort":            o.ReasoningEffort,
		"model_reasoning_summary":           o.ReasoningSummary,
		"model_verbosity":                   o.Verbosity,
		"web_search":                        o.WebSearch,
		"experimental_realtime_ws_base_url": o.RealtimeURL,
	} {
		if value != "" {
			d.Config[key] = value
		}
	}
	if o.ContextWindow != nil {
		d.Config["model_context_window"] = int(*o.ContextWindow)
	}
	if o.CompactLimit != nil {
		d.Config["model_auto_compact_token_limit"] = int(*o.CompactLimit)
	}
	if o.NetworkAccess != nil {
		d.NetworkAccess = o.NetworkAccess
		d.Config[codexSandboxWorkspaceWriteKey] = map[string]any{"network_access": *o.NetworkAccess}
	}

	if o.CatalogURL != "" {
		provider["model_catalog_url"] = o.CatalogURL
	}
	if o.WebSockets != nil {
		provider["supports_websockets"] = *o.WebSockets
	}
	if o.StandaloneSearch != nil {
		provider["supports_standalone_web_search"] = *o.StandaloneSearch
	}
	for key, value := range map[string]*int32{
		"request_max_retries":          o.RequestRetries,
		"stream_max_retries":           o.StreamRetries,
		"stream_idle_timeout_ms":       o.IdleTimeout,
		"websocket_connect_timeout_ms": o.ConnectTimeout,
	} {
		if value != nil {
			provider[key] = int(*value)
		}
	}

	features := map[string]any{}
	for key, value := range map[string]*bool{
		"api_key_model_discovery": o.ModelDiscovery,
		"image_generation":        o.ImageGeneration,
		"responses_websockets_v2": o.WebSocketsV2,
		"goals":                   o.Goals,
	} {
		if value != nil {
			features[key] = *value
		}
	}
	if len(features) > 0 {
		d.Config["features"] = features
	}
}
