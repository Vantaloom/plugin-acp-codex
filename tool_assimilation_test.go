package main

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
	"vantaloom.dev/sdk/go/harness"
)

func TestCodexAdapterDeclaresNativeToolAssimilation(t *testing.T) {
	h := adapterkit.NewHandler(codexAdapterSpec())
	res, err := h.DescribeAdapter(context.Background(), connect.NewRequest(&acphostv1.DescribeAdapterRequest{}))
	if err != nil {
		t.Fatalf("DescribeAdapter: %v", err)
	}
	var rules []harness.ToolAssimilationRule
	for _, pr := range res.Msg.GetRuntime().GetToolAssimilationRules() {
		var disp harness.SubagentDispatchMode
		if pr.GetSubagentDispatch() == acphostv1.SubagentDispatchMode_SUBAGENT_DISPATCH_MODE_DETACHED {
			disp = harness.SubagentDispatchDetached
		}
		var trait harness.ToolTrait
		if pr.GetTrait() == acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_FREEFORM_PATCH {
			trait = harness.ToolTraitFreeformPatch
		} else if pr.GetTrait() == acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_WEB_SEARCH {
			trait = harness.ToolTraitWebSearch
		}
		rules = append(rules, harness.ToolAssimilationRule{
			NativeNames:      pr.GetNativeNames(),
			FlowKind:         pr.GetFlowKind(),
			ActionLabel:      pr.GetActionLabel(),
			ACPKind:          pr.GetAcpKind(),
			CanonicalTool:    pr.GetCanonicalTool(),
			Trait:            trait,
			SubagentDispatch: disp,
		})
	}
	p := harness.NewToolAssimilationProfile(res.Msg.GetRuntime().GetMcpMountPrefixes(), rules)

	cases := []struct {
		tool     string
		wantKind string
		wantVerb string
		detached bool
	}{
		{"update_plan", "plan", "计划", false},
		{"create_goal", "tool", "工具", false},
		{"request_user_input", "plan-question", "提问", false},
		{"spawn_agent", "subagent", "子代理", true},
		{"spawnAgent", "subagent", "子代理", true},
		{"multi_agent_v1", "subagent", "子代理", false},
		{"wait_agent", "subagent", "子代理", false},
		{"view_image", "read", "读取", false},
		{"web_search", "search", "搜索", false},
		{"apply_patch", "change", "编辑", false},
		{"exec_command", "tool", "运行", false},
		{"write_stdin", "tool", "发送输入", false},
		{"sleep", "tool", "等待", false},
		{"imagegen", "read", "生成", false},
		{"request_user_input_async", "plan-question", "提问", false},
		{"sendMessage", "subagent", "子代理", false},
		{"listAgents", "subagent", "子代理", false},
		{"stop_agent", "subagent", "子代理", false},
		{"review", "tool", "审查", false},
		{"vantaloom_goal", "plan", "目标", false},
	}
	for _, tc := range cases {
		fk, al, _, _, _ := harness.ClassifyToolWithProfile(p, tc.tool, "", "")
		if fk != tc.wantKind || al != tc.wantVerb {
			t.Fatalf("%s: got %s/%s, want %s/%s", tc.tool, fk, al, tc.wantKind, tc.wantVerb)
		}
		if got := p.IsDetachedSubagentDispatch(tc.tool); got != tc.detached {
			t.Fatalf("%s: detached = %v, want %v", tc.tool, got, tc.detached)
		}
	}
}
