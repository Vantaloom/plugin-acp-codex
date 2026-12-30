export const envKey = "VTL_CODEX_DIRECT_OPTIONS"

export const fields = {
  model_provider: "text",
  model: "text",
  review_model: "text",
  model_reasoning_effort: ["minimal", "low", "medium", "high", "xhigh", "max"],
  model_reasoning_summary: ["auto", "concise", "detailed", "none"],
  model_verbosity: ["low", "medium", "high"],
  model_context_window: "number",
  model_auto_compact_token_limit: "number",
  supports_websockets: "boolean",
  responses_websockets_v2: "boolean",
  experimental_realtime_ws_base_url: "text",
  websocket_connect_timeout_ms: "number",
  stream_idle_timeout_ms: "number",
  request_max_retries: "number",
  stream_max_retries: "number",
  api_key_model_discovery: "boolean",
  model_catalog_url: "text",
  web_search: ["live", "cached", "disabled"],
  supports_standalone_web_search: "boolean",
  image_generation: "boolean",
  goals: "boolean",
  network_access: "boolean",
} as const

export type Values = Record<string, string | number | boolean>

export type Form = Record<string, string>

// Header overrides are public configuration. Leave pre-existing private headers
// alone and never show their values in the editor.
const sensitive = /^(?:proxy-)?authorization$|cookie|token|secret|api[-_]?key|password/i
export function privateHeader(name: string) {
  return sensitive.test(name)
}

export function parseOptions(form: Form, url: string) {
  const options: Values = {}
  for (const [key, type] of Object.entries(fields)) {
    const value = form[key]?.trim()
    if (!value) continue
    if (type === "number") {
      const n = Number(value)
      if (!/^\d+$/.test(value) || n > 2147483647 || (!key.endsWith("_retries") && n === 0)) throw Error(key)
      options[key] = n
    } else if (type === "boolean") {
      if (value !== "true" && value !== "false") throw Error(key)
      options[key] = value === "true"
    } else {
      if (type !== "text" && !(type as readonly string[]).includes(value)) throw Error(key)
      if (key === "model_provider" && (!/^[A-Za-z0-9_-]+$/.test(value) || ["openai","ollama","lmstudio"].includes(value))) throw Error(key)
      if (key.endsWith("_url")) {
        const base = new URL(url.includes("://") ? url : "https://" + url)
        const candidate = new URL(value)
        const protocol = key === "model_catalog_url" ? base.protocol : base.protocol.replace(/^http/, "ws")
        if (candidate.host !== base.host || candidate.protocol !== protocol || candidate.username ||
            candidate.password || candidate.search || candidate.hash) throw Error(key)
      }
      options[key] = value
    }
  }
  if (Number(options.model_auto_compact_token_limit) > Number(options.model_context_window)) {
    throw Error("model_auto_compact_token_limit")
  }
  return options
}

export function parseHeaders(raw: string, existing: Readonly<Record<string,string>> = {}) {
  const headers = Object.fromEntries(Object.entries(existing).filter(([key]) => privateHeader(key)))
  const seen = new Set<string>()
  for (const line of raw.split("\n")) {
    if (!line.trim()) continue
    const colon = line.indexOf(":")
    const key = line.slice(0,colon).trim()
    const value = line.slice(colon+1).trim()
    if (colon < 1 || !/^[!#$%&'*+.^_`|~a-zA-Z0-9-]+$/.test(key) || !value || privateHeader(key) ||
        /[\x00-\x1f\x7f]/.test(value) || seen.has(key.toLowerCase())) throw Error("headers")
    headers[key] = value
    seen.add(key.toLowerCase())
  }
  return headers
}
