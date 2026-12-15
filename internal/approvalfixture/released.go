//go:build released_backend

package main

import (
	"net/http"

	"github.com/ebarron/netapp-chat-service/server"
)

func chatHandler(deps *server.ChatDeps) http.Handler {
	return server.New(deps).Handler()
}
