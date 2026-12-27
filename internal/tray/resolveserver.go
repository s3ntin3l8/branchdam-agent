package tray

import (
	"encoding/json"
	"net/http"
	"slices"
)

// ResolveServerInput is what the settings window's Resolve project server
// form saves. An empty Port means 5432. An empty Password keeps the stored
// one while Host, Port and User are unchanged.
type ResolveServerInput struct {
	Host     string `json:"host"`
	Port     string `json:"port"`
	Database string `json:"database"`
	User     string `json:"user"`
	Password string `json:"password"`
	UseTLS   bool   `json:"useTls"`
}

// ResolveServerView is that form's state, set on the Resolve IntegrationView
// only. It never carries the password, and SettingsView.withoutResolveServer
// keeps it out of the unauthenticated status JSON.
type ResolveServerView struct {
	// ConfigFileOnly: the stored databaseUrl is one the form cannot express
	// (a file: URL, a ${VAR} placeholder, ...), so every server field below
	// is empty.
	ConfigFileOnly bool
	Host           string
	Port           string
	Database       string
	User           string
	UseTLS         bool
	PasswordStored bool
	// DetectServer and IncludeLocal are the effective values of
	// integrations.resolvedb.detectServer and includeLocal.
	DetectServer bool
	IncludeLocal bool
}

// withoutResolveServer is v with every IntegrationView's ResolveServer
// cleared. v's own slice is left alone.
func (v SettingsView) withoutResolveServer() SettingsView {
	v.Integrations = slices.Clone(v.Integrations)
	for i := range v.Integrations {
		v.Integrations[i].ResolveServer = nil
	}
	return v
}

// handleAPISettingsResolveServer is POST /api/settings/resolve-server. The
// body holds a password, so a decode error is not echoed back.
func (s *StatusServer) handleAPISettingsResolveServer(w http.ResponseWriter, r *http.Request) {
	if s.Settings == nil {
		http.Error(w, "settings not configured", http.StatusServiceUnavailable)
		return
	}
	var req ResolveServerInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := s.Settings.SetResolveServer(req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.writeJSON(w, http.StatusOK, s.Settings.Snapshot())
}
