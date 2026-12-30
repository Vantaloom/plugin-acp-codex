import { test } from "node:test"
import assert from "node:assert/strict"
import { defaults, parseOptions, parseHeaders, origins, envKey } from "./options"

test("endpoint-specific defaults and explicit false/zero survive saving", () => {
  for (const base of origins) {
    const preset = defaults(base)
    assert.equal(preset.model_catalog_url, base + "/models")
    assert.equal(preset.experimental_realtime_ws_base_url, base.replace("https:", "wss:"))
    const options = parseOptions({
      supports_websockets: "false", request_max_retries: "0", model_context_window: "500000",
      network_access: "false", model_reasoning_effort: "max", goals: "",
    }, base)
    const extraEnv = { [envKey]: JSON.stringify(options) }
    assert.deepEqual(JSON.parse(extraEnv[envKey]), {
      supports_websockets: false, request_max_retries: 0, network_access: false,
      model_reasoning_effort: "max", model_context_window: 500000,
    })
  }
  assert.deepEqual(defaults("https://free.pirten.com.example"), {})
})

test("reject invalid budgets, foreign catalog URLs, and duplicate or private headers", () => {
  const base = origins[0]!
  assert.throws(() => parseOptions({model_context_window: "100"}, base))
  assert.throws(() => parseOptions({model_catalog_url: origins[1] + "/models"}, base))
  assert.throws(() => parseOptions({experimental_realtime_ws_base_url: "ws://api.pirten.com"}, base))
  assert.throws(() => parseOptions({stream_idle_timeout_ms: "-5"}, base))
  assert.throws(() => parseHeaders("X-A: a\nx-a: b"))
  assert.throws(() => parseHeaders("Authorization: value"))
  assert.deepEqual(parseHeaders("X-Test: a:b", {"X-Token":"existing","X-Old":"remove"}), {
    "X-Token":"existing","X-Test":"a:b",
  })
})
