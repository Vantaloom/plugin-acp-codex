import {
  createAcpAgentPlugin,
  createLobeAgentBrandIcon,
  LobeBrandIcons,
} from "@vantaloom/plugin-sdk";

const CodexBrandIcon = createLobeAgentBrandIcon(
  LobeBrandIcons.Codex,
  "CodexBrandIcon"
);

export default createAcpAgentPlugin({
  runtimeId: "codex",
  pluginId: "official.acp-codex",
  defaultName: "Codex",
  order: 18,
  description:
    "Codex ACP 独立适配器插件（official.acp-codex）：停用或卸载时同步撤下专属设置页、默认模型图标、原生 auto 权限映射与思考档位声明。",
  brandIcon: CodexBrandIcon,
  defaultModelIcon: LobeBrandIcons.Codex,
  supportsNativeAutoPermission: true,
  supportsHostAutoMode: true,
  subagentModels: {
    mode: "list",
    supportsInheritSwitch: false,
  },
  resolvePoolEffort: () => ({
    levels: ["low", "medium", "high", "xhigh"],
    defaultLevel: "medium",
  }),
});
