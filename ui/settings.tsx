import * as React from "react"
import type { Context } from "@vantaloom/workbench-kernel"
import {
  createLobeAgentBrandIcon, LobeBrandIcons, registerMessages, useT,
  SETTINGS_DIALOG_IDS, SETTINGS_PAGE_GROUPS, settingsPagesList, type SettingsPageContribution,
} from "@vantaloom/plugin-sdk"
import {
  AcpAdapterSettingsPage, useAgentRuntimes, useAcpRuntimeOverrides, type AcpRuntimeOverride,
} from "@vantaloom/plugin-sdk/plugins/acp/api"
import { ACP_AGENT_KINDS, type AcpAgentKindEntry } from "@vantaloom/plugin-sdk/plugins/acp/extension-points"
import { Button } from "@vantaloom/ui/components/button"
import { Input } from "@vantaloom/ui/components/input"
import { Textarea } from "@vantaloom/ui/components/textarea"
import { OptionSelect } from "@vantaloom/ui/components/option-select"
import { toast } from "@vantaloom/ui/components/sonner"
import { messages } from "./i18n"
import { defaults, envKey, fields, origins, parseHeaders, parseOptions, pirtenModel, privateHeader, type Form } from "./options"

const brand = createLobeAgentBrandIcon(LobeBrandIcons.Codex, "CodexBrandIcon")
const row = "flex min-h-12 items-center justify-between gap-4 border-b border-border px-4 py-2 text-body"
const card = "overflow-hidden rounded-xl border border-border bg-background"

function Advanced({ profile, ns }: { profile: AcpRuntimeOverride; ns: string }) {
  const t = useT(ns)
  const service = useAgentRuntimes()
  const url = profile.directBaseUrl ?? ""
  const preset = defaults(url)
  const [busy, setBusy] = React.useState(false)
  const [form, setForm] = React.useState<Form | null>(() => {
    try {
      const parsed = JSON.parse(profile.extraEnv?.[envKey] ?? "{}")
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return null
      return Object.fromEntries(Object.entries(parsed).map(([key, value]) => [key, String(value)]))
    } catch {
      return null
    }
  })
  const [headers, setHeaders] = React.useState(() => Object.entries(profile.directHeaders ?? {})
    .filter(([key]) => !privateHeader(key)).map(([key, value]) => key + ": " + value).join("\n"))

  async function save() {
    if (!service || busy || !form) return
    const extraEnv = { ...profile.extraEnv }
    let directHeaders
    try {
      const options = parseOptions(form, url)
      if (Object.keys(options).length) extraEnv[envKey] = JSON.stringify(options)
      else delete extraEnv[envKey]
      directHeaders = parseHeaders(headers, profile.directHeaders)
    } catch (e) {
      toast.error(t("invalid", { field: e instanceof Error ? e.message : "Codex" }))
      return
    }
    setBusy(true)
    try {
      await service.upsertOverride({ runtimeId: profile.runtimeId, extraEnv, directHeaders })
      toast.success(t("saved"))
    } catch {
      toast.error(t("failed"))
    } finally {
      setBusy(false)
    }
  }

  return <details className={card}>
    <summary className="cursor-pointer px-4 py-3 text-body font-medium">
      {profile.displayName || profile.runtimeId} · {t("advanced")}
    </summary>
    <p className="px-4 pb-2 text-label text-muted-foreground">{t("hint")}</p>
    {form === null ? <p role="alert" className="px-4 text-body">{t("invalid", {field: envKey})}</p> :
      Object.entries(fields).map(([key, type]) => {
      const value = form[key] ?? ""
      const fallback = preset[key]
      const placeholder = typeof fallback === "boolean" ? t(fallback ? "on" : "off") : String(fallback ?? t("auto"))
      const update = (next: string) => setForm(old => ({ ...old, [key]: next }))
      const choices = type === "boolean" ? [{ value: "true", label: t("on") }, { value: "false", label: t("off") }]
        : typeof type === "string" ? null : type.map(option => ({value: option, label: option}))
      return <div className={row} key={key}>
        <span>{t(key)}</span>
        {choices ? <OptionSelect className="w-64" size="sm" aria-label={t(key)} value={value || "inherit"}
          onValueChange={next => update(next === "inherit" ? "" : next)}
          options={[{value: "inherit", label: t("auto") + (fallback === undefined ? "" : " · " + placeholder)}, ...choices]} />
        : <Input aria-label={t(key)} className="h-8 w-80 font-mono text-label" value={value}
            placeholder={placeholder} inputMode={type === "number" ? "numeric" : "text"}
            onChange={event => update(event.target.value)} />}
      </div>
    })}
    <label className="flex flex-col gap-2 px-4 py-3 text-body">
      {t("headers")}
      <Textarea className="font-mono text-label" value={headers} onChange={event => setHeaders(event.target.value)}
        placeholder={preset.model ? "x-openai-actor-authorization: local-image-extension" : ""} />
    </label>
    <div className="flex justify-end gap-2 px-4 pb-3">
      <Button size="sm" variant="outline" disabled={busy} onClick={() => { setForm({}); setHeaders("") }}>{t("reset")}</Button>
      <Button size="sm" disabled={busy || !service || !form} onClick={() => void save()}>{t("save")}</Button>
    </div>
  </details>
}

function PirtenSetup({ns}: {ns: string}) {
  const t = useT(ns)
  const service = useAgentRuntimes()
  const [name, setName] = React.useState("Pirten Codex")
  const [endpoint, setEndpoint] = React.useState<string>(origins[0]!)
  const [key, setKey] = React.useState("")
  const [busy, setBusy] = React.useState(false)

  async function create() {
    if (!service || busy || !key.trim() || !name.trim()) return
    setBusy(true)
    try {
      await service.upsertOverride({
        runtimeId: "pirten-codex--" + crypto.randomUUID(), baseRuntimeId: "pirten-codex",
        displayName: name.trim(), defaultTrackMode: "direct", directBaseUrl: endpoint, directApiKey: key.trim(),
        directModels: [{id: pirtenModel, label: pirtenModel, isDefault: true}],
        directModelsFilterInitialized: true, enabledDirectModels: [pirtenModel],
      })
      setKey("")
      toast.success(t("saved"))
    } catch {
      toast.error(t("failed"))
    } finally {
      setBusy(false)
    }
  }

  return <section className={card}>
    <label className={row}>{t("name")}
      <Input className="h-8 w-80" value={name} onChange={event => setName(event.target.value)} />
    </label>
    <div className={row}>
      <span>{t("endpoint")}</span>
      <OptionSelect size="sm" className="w-80" aria-label={t("endpoint")} value={endpoint}
        options={origins.map(value => ({ value, label: value }))}
        onValueChange={value => { setEndpoint(value); setKey("") }} />
    </div>
    <label className={row}>API Key
      <Input type="password" autoComplete="off" className="h-8 w-80" value={key} onChange={event => setKey(event.target.value)} />
    </label>
    <div className={row}>
      <span className="font-mono text-label">{pirtenModel}</span>
      <Button size="sm" disabled={busy || !name.trim() || !key.trim() || !service} onClick={() => void create()}>{t("create")}</Button>
    </div>
  </section>
}

function Settings({runtimeId, name, ns}: {runtimeId: string; name: string; ns: string}) {
  const node = useAgentRuntimes()?.nodeId ?? "local"
  const profiles = useAcpRuntimeOverrides().filter(profile =>
    (profile.baseRuntimeId === runtimeId || profile.runtimeId === runtimeId) &&
    profile.defaultTrackMode === "direct" && !/\/chat\/completions?\/?#?$/i.test(profile.directBaseUrl ?? ""))
  return <div className="flex flex-col gap-4" key={node}>
    {runtimeId === "pirten-codex" && <PirtenSetup ns={ns} />}
    {profiles.map(profile => <Advanced key={profile.runtimeId + ":" + profile.directBaseUrl} profile={profile} ns={ns} />)}
    <AcpAdapterSettingsPage runtimeId={runtimeId} defaultDisplayName={name} />
  </div>
}

export function codexPlugin(runtimeId: string, pluginId: string, name: string) {
  const pirten = runtimeId === "pirten-codex"
  const order = pirten ? 19 : 18
  return {
    inject: ["ui", "agentRuntimes"],
    apply(ctx: Context) {
      ctx.effect(() => registerMessages(pluginId, messages))
      ctx.ui.contribute<AcpAgentKindEntry>(ACP_AGENT_KINDS, {
        id: runtimeId, runtimeId, pluginId, defaultName: name, order,
        brandIcon: brand, defaultModelIcon: LobeBrandIcons.Codex,
        supportsNativeAutoPermission: !pirten, supportsHostAutoMode: true, directProtocol: "openai-responses",
        subagentModels: { mode: "list", supportsInheritSwitch: false },
        resolvePoolEffort: model => ({
          levels: pirten || model === pirtenModel ? ["low", "medium", "high", "xhigh", "max"] : ["low", "medium", "high", "xhigh"],
          defaultLevel: pirten || model === pirtenModel ? "max" : "medium",
        }),
      })
      const page: SettingsPageContribution = {
        id: "acp-" + runtimeId, group: "extensions", order, icon: brand, label: name, mode: "scroll",
        render: () => <Settings runtimeId={runtimeId} name={name} ns={pluginId} />,
      }
      ctx.ui.contribute(settingsPagesList(SETTINGS_DIALOG_IDS.extensions), page)
      ctx.ui.contribute(settingsPagesList(SETTINGS_DIALOG_IDS.settings), {
        ...page, group: SETTINGS_PAGE_GROUPS.agent, requiresPin: true,
      })
    },
  }
}
