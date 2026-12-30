import type { Context } from "@vantaloom/workbench-kernel"
import { LobeBrandIcons, registerMessages } from "@vantaloom/plugin-sdk"
import { createAcpAgentPlugin, createLobeAgentBrandIcon } from "@vantaloom/plugin-sdk/plugins/acp/api"

import { DirectSettings } from "./direct-settings"
import { messages, NS } from "./i18n"
import { snapshotOptions } from "./options"

const codex = createAcpAgentPlugin({
  runtimeId: "codex",
  pluginId: NS,
  defaultName: "Codex",
  order: 18,
  brandIcon: createLobeAgentBrandIcon(LobeBrandIcons.Codex, "CodexBrandIcon"),
  defaultModelIcon: LobeBrandIcons.Codex,
  supportsNativeAutoPermission: true,
  supportsHostAutoMode: true,
  directProtocol: "openai-responses",
  directSettings: { Editor: DirectSettings, snapshot: snapshotOptions },
  subagentModels: { mode: "list", supportsInheritSwitch: false },
  resolvePoolEffort: () => ({
    levels: ["low", "medium", "high", "xhigh", "max"],
    defaultLevel: "medium",
  }),
})

export const inject = codex.inject

export function apply(ctx: Context) {
  ctx.effect(() => registerMessages(NS, messages))
  return codex.apply(ctx)
}
