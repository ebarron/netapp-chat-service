//go:build !released_backend

package main

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/ebarron/netapp-chat-service/agent"
	"github.com/ebarron/netapp-chat-service/server"
)

func chatHandler(deps *server.ChatDeps) http.Handler {
	return server.NewWithOptions(deps,
		server.WithApprovalDescriber(func(_ context.Context, call agent.ApprovalRequest) (string, string) {
			if call.OriginalName != "modify_volume" || call.ServerID != "fixture-eseries" {
				return "", ""
			}
			var args struct{ Operation, Volume, Array string }
			if json.Unmarshal(call.Call.Input, &args) != nil || args.Volume == "" || args.Array == "" {
				return "", ""
			}
			action := map[string]string{"delete": "Delete volume", "update": "Update volume"}[args.Operation]
			if action == "" {
				return "", ""
			}
			return action, args.Volume + " on " + args.Array
		}),
		// Represents the fixture's already-authenticated decision middleware.
		server.WithApprovalActor(func(*http.Request) string { return "fixture operator" }),
	).Handler()
}
