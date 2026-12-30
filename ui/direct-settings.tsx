import * as React from "react"
import type { AcpRuntimeOverride } from "@vantaloom/plugin-sdk/plugins/acp/api"
import { useT } from "@vantaloom/plugin-sdk/shared/i18n"
import { Button } from "@vantaloom/ui/components/button"
import { Input } from "@vantaloom/ui/components/input"
import { OptionSelect } from "@vantaloom/ui/components/option-select"
import { SettingsCard, SettingsRow, SettingsRowLabel } from "@vantaloom/ui/components/settings-card"
import { toast } from "@vantaloom/ui/components/sonner"
import { Textarea } from "@vantaloom/ui/components/textarea"

import { NS } from "./i18n"
import {
  envKey,
  fields,
  isChatEndpoint,
  parseHeaders,
  parseOptions,
  privateHeader,
  readForm,
} from "./options"

interface DirectSettingsProps {
  profile: AcpRuntimeOverride
  savePatch: (patch: AcpRuntimeOverride) => Promise<boolean>
}

export function DirectSettings({ profile, savePatch }: DirectSettingsProps) {
  const t = useT(NS)
  const [busy, setBusy] = React.useState(false)
  const [form, setForm] = React.useState(() => readForm(profile.extraEnv?.[envKey]))
  const [headers, setHeaders] = React.useState(() =>
    Object.entries(profile.directHeaders ?? {})
      .filter(([name]) => !privateHeader(name))
      .map(([name, value]) => name + ": " + value)
      .join("\n")
  )
  const url = profile.directBaseUrl ?? ""
  if (isChatEndpoint(url)) return null

  async function save() {
    if (busy || !form) return
    const extraEnv = { ...profile.extraEnv }
    let directHeaders
    try {
      const options = parseOptions(form, url)
      if (Object.keys(options).length) extraEnv[envKey] = JSON.stringify(options)
      else delete extraEnv[envKey]
      directHeaders = parseHeaders(headers, profile.directHeaders)
    } catch (err) {
      const field = err instanceof Error ? err.message : envKey
      toast.error(t("invalid", { field: field in fields || field === "headers" ? t(field) : field }))
      return
    }

    setBusy(true)
    try {
      if (await savePatch({ runtimeId: profile.runtimeId, extraEnv, directHeaders })) {
        toast.success(t("saved"))
      }
    } finally {
      setBusy(false)
    }
  }

  function reset() {
    setForm({})
    setHeaders("")
  }

  return (
    <SettingsCard>
      <details>
        <summary className="cursor-pointer px-4 py-3 text-body font-medium">{t("advanced")}</summary>
        <p className="px-4 pb-2 text-label text-muted-foreground">{t("hint")}</p>
        {form === null && (
          <p role="alert" className="px-4 text-body">
            {t("invalid", { field: envKey })}
          </p>
        )}
        {form &&
          Object.entries(fields).map(([key, type]) => (
            <OptionRow
              key={key}
              label={t(key)}
              type={type}
              value={form[key] ?? ""}
              onChange={(value) => setForm((current) => ({ ...current, [key]: value }))}
            />
          ))}
        <label className="flex flex-col gap-2 px-4 py-3 text-body">
          {t("headers")}
          <Textarea
            className="font-mono text-label"
            value={headers}
            onChange={(event) => setHeaders(event.target.value)}
          />
        </label>
        <div className="flex justify-end gap-2 px-4 pb-3">
          <Button size="sm" variant="outline" disabled={busy} onClick={reset}>
            {t("reset")}
          </Button>
          <Button size="sm" disabled={busy || !form} onClick={() => void save()}>
            {t("save")}
          </Button>
        </div>
      </details>
    </SettingsCard>
  )
}

interface OptionRowProps {
  label: string
  type: (typeof fields)[keyof typeof fields]
  value: string
  onChange: (value: string) => void
}

function OptionRow({ label, type, value, onChange }: OptionRowProps) {
  const t = useT(NS)
  const choices = [{ value: "inherit", label: t("auto") }]
  if (type === "boolean") {
    choices.push({ value: "true", label: t("on") }, { value: "false", label: t("off") })
  } else if (typeof type !== "string") {
    for (const option of type) choices.push({ value: option, label: option })
  }

  return (
    <SettingsRow>
      <SettingsRowLabel>{label}</SettingsRowLabel>
      {type === "text" || type === "number" ? (
        <Input
          aria-label={label}
          className="h-8 w-64 font-mono text-label"
          value={value}
          placeholder={t("auto")}
          inputMode={type === "number" ? "numeric" : "text"}
          onChange={(event) => onChange(event.target.value)}
        />
      ) : (
        <OptionSelect
          aria-label={label}
          className="w-64"
          size="sm"
          value={value || "inherit"}
          options={choices}
          onValueChange={(next) => onChange(next === "inherit" ? "" : next)}
        />
      )}
    </SettingsRow>
  )
}
