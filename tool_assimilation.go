package main

import acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"

var codexMCPMountPrefixes = []string{
	"mcp__vantaloom__",
	"functions.",
	"multi_tool_use.",
}

var codexToolAssimilationRules = []*acphostv1.NativeToolAssimilationRule{
	{
		NativeNames:   []string{"update_plan"},
		FlowKind:      "plan",
		ActionLabel:   "计划",
		AcpKind:       "think",
		CanonicalTool: "vantaloom_plan",
	},
	{
		// request_user_input_async: the questions of an async agent message (the bridge reports them as this call);
		// shown, never a form — the answer is the user's next message (L81).
		NativeNames: []string{"request_user_input", "request_user_input_async"},
		FlowKind:    "plan-question",
		ActionLabel: "提问",
		AcpKind:     "think",
	},
	{
		// clock.sleep (a `sleep` item): the wait row, titled by how long (L81).
		NativeNames:   []string{"sleep"},
		FlowKind:      "tool",
		ActionLabel:   "等待",
		AcpKind:       "other",
		CanonicalTool: "vantaloom_wait",
	},
	{
		// write_stdin (item/commandExecution/terminalInteraction): input sent to a running command.
		NativeNames:   []string{"write_stdin"},
		FlowKind:      "tool",
		ActionLabel:   "发送输入",
		AcpKind:       "execute",
		CanonicalTool: "vantaloom_process_input",
	},
	{
		// imagegen (an `imageGeneration` item): the image it saved.
		NativeNames:   []string{"imagegen", "image_generation"},
		FlowKind:      "read",
		ActionLabel:   "生成",
		AcpKind:       "read",
		CanonicalTool: "vantaloom_read_file",
	},
	{
		// /review (enteredReviewMode … exitedReviewMode): one row, the review in it.
		NativeNames: []string{"review"},
		FlowKind:    "tool",
		ActionLabel: "审查",
		AcpKind:     "other",
	},
	{
		NativeNames:      []string{"spawn_agent", "spawnAgent"},
		FlowKind:         "subagent",
		ActionLabel:      "子代理",
		AcpKind:          "think",
		SubagentDispatch: acphostv1.SubagentDispatchMode_SUBAGENT_DISPATCH_MODE_DETACHED,
	},
	{
		NativeNames: []string{"multi_agent_v1", "send_input", "sendInput", "resume_agent", "resumeAgent", "close_agent", "closeAgent", "followup_task", "followupTask", "interrupt_agent", "interruptAgent", "wait_agent",
			// Multi-agent v2 / v3 (L81).
			"send_message", "sendMessage", "list_agents", "listAgents", "stop_agent", "stopAgent", "list_agent_models", "listAgentModels"},
		FlowKind:    "subagent",
		ActionLabel: "子代理",
		AcpKind:     "think",
	},
	{
		NativeNames:   []string{"list_dir", "list_directory", "ls"},
		FlowKind:      "read",
		ActionLabel:   "探索",
		AcpKind:       "read",
		CanonicalTool: "vantaloom_glob",
	},
	{
		NativeNames:   []string{"view_image", "read_file", "view_file", "cat"},
		FlowKind:      "read",
		ActionLabel:   "读取",
		AcpKind:       "read",
		CanonicalTool: "vantaloom_read_file",
	},
	{
		NativeNames: []string{"read_mcp_resource", "list_mcp_resources"},
		FlowKind:    "read",
		ActionLabel: "读取",
		AcpKind:     "read",
		Trait:       acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_MCP_RESOURCE,
	},
	{
		NativeNames:   []string{"find_files", "glob"},
		FlowKind:      "search",
		ActionLabel:   "搜索",
		AcpKind:       "search",
		CanonicalTool: "vantaloom_glob",
	},
	{
		NativeNames:   []string{"grep_files", "search_files", "grep", "rg"},
		FlowKind:      "search",
		ActionLabel:   "搜索",
		AcpKind:       "search",
		CanonicalTool: "vantaloom_grep",
	},
	{
		NativeNames:   []string{"web_search"},
		FlowKind:      "search",
		ActionLabel:   "搜索",
		AcpKind:       "search",
		CanonicalTool: "vantaloom_grep",
		Trait:         acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_WEB_SEARCH,
	},
	{
		NativeNames:   []string{"apply_patch", "patch"},
		FlowKind:      "change",
		ActionLabel:   "编辑",
		AcpKind:       "edit",
		CanonicalTool: "vantaloom_edit_file",
		Trait:         acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_FREEFORM_PATCH,
	},
	{
		NativeNames:   []string{"write_file"},
		FlowKind:      "change",
		ActionLabel:   "编辑",
		AcpKind:       "edit",
		CanonicalTool: "vantaloom_write_file",
	},
	{
		NativeNames:   []string{"edit_file"},
		FlowKind:      "change",
		ActionLabel:   "编辑",
		AcpKind:       "edit",
		CanonicalTool: "vantaloom_edit_file",
	},
	{
		NativeNames:   []string{"exec_command", "shell", "local_shell", "exec", "bash"},
		FlowKind:      "tool",
		ActionLabel:   "运行",
		AcpKind:       "execute",
		CanonicalTool: "vantaloom_exec",
	},
}
