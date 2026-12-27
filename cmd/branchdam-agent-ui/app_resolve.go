//go:build windows || darwin

package main

import (
	"encoding/json"
	"net/http"
)

// ResolveServerInput mirrors internal/tray's type of the same name, the same
// way PathMappingInput does.
type ResolveServerInput struct {
	Host     string `json:"host"`
	Port     string `json:"port"`
	Database string `json:"database"`
	User     string `json:"user"`
	Password string `json:"password"`
	UseTLS   bool   `json:"useTls"`
}

// SetResolveServer saves the Resolve project server form -- POST
// /api/settings/resolve-server's counterpart. The agent builds the database
// URL. Returns the refreshed settings JSON.
func (a *App) SetResolveServer(server ResolveServerInput) (string, error) {
	reqBody, err := json.Marshal(server)
	if err != nil {
		return "", err
	}
	body, err := a.agentRequest(http.MethodPost, "/api/settings/resolve-server", reqBody)
	if err != nil {
		return "", err
	}
	return string(body), nil
}
