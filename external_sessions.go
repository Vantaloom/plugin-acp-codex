package main

// 「导入已有会话」(L45): the agent's own Codex threads (read only) listed and read into canonical rounds.

import (
	"context"
	"errors"
	"strings"

	"vantaloom.dev/plugins/acp-codex/rollout"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

var sessionCatalog = adapterkit.NewSessionCatalog()

func listCodexThreads(ctx context.Context, req *acphostv1.AcpAdapterServiceListExternalSessionsRequest) (*acphostv1.AcpAdapterServiceListExternalSessionsResponse, error) {
	store, err := rollout.StoreFor(req.GetUserOverride())
	if err != nil {
		return nil, err
	}
	files, err := rollout.RolloutFiles(store.Sessions)
	if err != nil {
		return nil, err
	}
	pages, err := sessionCatalog.Peek(ctx, files, rollout.PeekRollout)
	if err != nil {
		return nil, err
	}
	names, err := rollout.ThreadNames(store.Home)
	if err != nil {
		return nil, err
	}
	return adapterkit.PageSessions(rollout.FoldThreads(pages, names), "codex", []string{store.Sessions}, req), nil
}

func importCodexThread(_ context.Context, req *acphostv1.AcpAdapterServiceImportExternalSessionRequest) (*acphostv1.AcpAdapterServiceImportExternalSessionResponse, error) {
	store, err := rollout.StoreFor(req.GetUserOverride())
	if err != nil {
		return nil, err
	}
	src := strings.TrimSpace(req.GetSourcePath())
	if src == "" {
		if strings.TrimSpace(req.GetSessionId()) == "" {
			return nil, errors.New("source_path or session_id is required")
		}
		if src, err = rollout.FindThreadLeaf(store, req.GetSessionId()); err != nil {
			return nil, err
		}
	}
	_, title, cwd, rounds, err := rollout.ImportCodexThread(store, src)
	if err != nil {
		return nil, err
	}
	return &acphostv1.AcpAdapterServiceImportExternalSessionResponse{Title: title, Cwd: cwd, Rounds: rounds}, nil
}
