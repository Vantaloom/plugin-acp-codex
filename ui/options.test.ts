import { test } from "node:test"
import assert from "node:assert/strict"
import { parseOptions, parseHeaders, envKey, snapshotOptions } from "./options"

test("manual provider settings and explicit false/zero survive saving", () => {
  for (const base of ["https://one.example/v1", "https://two.example/v1"]) {
    assert.deepEqual(parseOptions({}, base), {})
    const options = parseOptions(
      {
        supports_websockets: "false",
        request_max_retries: "0",
        model_context_window: "500000",
        network_access: "false",
        model_reasoning_effort: "max",
        goals: "",
      },
      base
    )
    const extraEnv = { [envKey]: JSON.stringify(options), unrelated: "other" }
    const profile = {
      runtimeId: "codex--one",
      directBaseUrl: base,
      extraEnv,
      directHeaders: { "X-Test": "local" },
    }
    assert.deepEqual(snapshotOptions(profile), {
      supports_websockets: false,
      request_max_retries: 0,
      network_access: false,
      model_reasoning_effort: "max",
      model_context_window: 500000,
    })
    assert.deepEqual(snapshotOptions({ ...profile, extraEnv: {} }), {})
    assert.equal(snapshotOptions({ ...profile, directBaseUrl: base + "/chat/completions" }), undefined)
    assert.equal(snapshotOptions({ ...profile, extraEnv: { [envKey]: "{" } }), undefined)
  }
})

test("reject invalid budgets, foreign catalog URLs, and duplicate or private headers", () => {
  const base = "https://one.example/v1"
  assert.throws(() =>
    parseOptions({ model_context_window: "100", model_auto_compact_token_limit: "101" }, base)
  )
  assert.throws(() => parseOptions({ model_catalog_url: "https://two.example/v1/models" }, base))
  assert.throws(() => parseOptions({ experimental_realtime_ws_base_url: "ws://one.example" }, base))
  assert.throws(() => parseOptions({ stream_idle_timeout_ms: "-5" }, base))
  assert.throws(() => parseHeaders("X-A: a\nx-a: b"))
  assert.throws(() => parseHeaders("Authorization: value"))
  assert.deepEqual(parseHeaders("X-Test: a:b", { "X-Token": "existing", "X-Old": "remove" }), {
    "X-Token": "existing",
    "X-Test": "a:b",
  })
})
