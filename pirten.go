package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"

	"connectrpc.com/connect"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1/acp_hostv1connect"
	"vantaloom.dev/sdk/go/acp/adapterkit"
	"vantaloom.dev/sdk/go/plugin"
	"vantaloom.dev/sdk/go/transport"
)

// SDK 1.2 assumes that every adapter without subscriptions defaults to
// the gateway. Pirten only supports direct connections.
type pirtenHandler struct{ *adapterkit.Handler }

func (h pirtenHandler) DescribeAdapter(ctx context.Context, req *connect.Request[acphostv1.DescribeAdapterRequest]) (*connect.Response[acphostv1.DescribeAdapterResponse], error) {
	res, err := h.Handler.DescribeAdapter(ctx, req)
	if err == nil {
		res.Msg.Runtime.DefaultTrackMode = acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT
	}
	return res, err
}

func (h pirtenHandler) PrepareLaunch(ctx context.Context, req *connect.Request[acphostv1.PrepareLaunchRequest]) (*connect.Response[acphostv1.PrepareLaunchResponse], error) {
	if req.Msg.GetTrackMode() == acphostv1.AgentTrackMode_AGENT_TRACK_MODE_UNSPECIFIED {
		req.Msg.TrackMode = acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT
	}
	return h.Handler.PrepareLaunch(ctx, req)
}

func runPirten() {
	spec := pirtenSpec()
	plugin.Run(spec.PluginID, func(env plugin.RuntimeEnv, _ *plugin.Scope, mux *http.ServeMux) error {
		spec.PluginDataDir = env.DataDir
		if env.DataDir != "" {
			if err := os.MkdirAll(filepath.Join(env.DataDir, "bin"), 0755); err != nil {
				return err
			}
		}
		mux.Handle(acp_hostv1connect.NewAcpAdapterServiceHandler(pirtenHandler{adapterkit.NewHandler(spec)}, transport.DefaultHandlerOptions()...))
		return nil
	})
}
