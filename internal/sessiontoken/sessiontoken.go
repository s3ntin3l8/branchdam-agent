// Package sessiontoken manages the shared secret internal/tray's loopback
// StatusServer (see its own statusapi.go) requires on every /api/* request,
// and that cmd/branchdam-agent-ui reads to authenticate against that same
// server. Split out of internal/tray specifically so the UI binary never
// needs to import internal/tray -- that package's fyne.io/systray
// dependency has no business in a process with no tray menu of its own.
package sessiontoken

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/agentlog"
)

// FileName names the file Generate writes, and Read reads, beside
// agent.log. File permissions (0600) are the auth boundary for this
// single-user loopback agent -- the same reasoning the branchDAM server
// API key already relies on -- and keeping it out of argv/env avoids the
// usual process-listing exposure of a token passed as a flag.
const FileName = "session.token"

// Generate creates a fresh random token for this tray process's lifetime,
// writes it to FileName beside agent.log, and returns it so the caller can
// wire it into StatusServer.Token. Meant to be called once per tray start:
// a restart always gets a new token, so a stale token file surviving a
// killed process can never be replayed against a successor, and a crash
// between writing the file and the server actually serving never leaves a
// live token behind for a process that no longer exists.
func Generate() (string, error) {
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	if err := write(token); err != nil {
		return "", err
	}
	// A bound-address file surviving a crashed predecessor must not steer
	// clients (and this fresh token) to its old address; the tray rewrites
	// it once it has bound. Best-effort: a locked file (Windows sharing
	// violation, AV) must not disable the API auth this token provides,
	// and the post-Listen WriteAddr replaces stale content anyway.
	if err := RemoveAddr(); err != nil {
		slog.Warn("could not remove a stale bound-status-address file", "err", err)
	}
	return token, nil
}

// Read returns the token the running tray last wrote via Generate. Callers
// (cmd/branchdam-agent-ui) should call this fresh before every request
// rather than caching the result: the tray may not be running at all, or
// may have restarted (and rotated its token) since the caller last read
// it, and there is no notification path for either -- a stale cached
// token just gets a 401 on the next request. A missing file is reported
// via the file-not-found error as-is, deliberately, so a caller can give
// its own "the agent doesn't appear to be running" message rather than
// this package guessing at one.
func Read() (string, error) {
	path, err := path()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("sessiontoken: generate: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func path() (string, error) {
	logPath, err := agentlog.Path()
	if err != nil {
		return "", fmt.Errorf("sessiontoken: locate directory: %w", err)
	}
	return filepath.Join(filepath.Dir(logPath), FileName), nil
}

func write(token string) error {
	path, err := path()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("sessiontoken: create directory: %w", err)
	}
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		return fmt.Errorf("sessiontoken: write: %w", err)
	}
	// os.WriteFile only applies its mode argument when it creates the
	// file -- a pre-existing session.token left behind with looser
	// permissions (a prior build's bug, a manual edit) would otherwise
	// keep them. Chmod unconditionally, after every write, to retighten
	// regardless of whether this call created or overwrote the file.
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("sessiontoken: tighten permissions: %w", err)
	}
	return nil
}

// AddrFileName names the file WriteAddr writes beside FileName: the
// address the running tray's status server actually bound.
const AddrFileName = "status.addr"

// WriteAddr records the address the status server actually bound, so
// clients dial it rather than re-reading tray.statusAddr from config.yaml,
// which an edit can move ahead of the restart that rebinds it. Atomic
// (temp file, fsync, rename) and 0600, like the token.
func WriteAddr(addr string) error {
	p, err := addrPath()
	if err != nil {
		return err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("sessiontoken: create directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, AddrFileName+".*.tmp")
	if err != nil {
		return fmt.Errorf("sessiontoken: write address: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("sessiontoken: write address: %w", err)
	}
	if _, err := tmp.WriteString(addr); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("sessiontoken: write address: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("sessiontoken: write address: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("sessiontoken: write address: %w", err)
	}
	if err := os.Rename(tmpName, p); err != nil {
		cleanup()
		return fmt.Errorf("sessiontoken: write address: %w", err)
	}
	return nil
}

// ReadAddr returns the address WriteAddr recorded. A missing file is
// returned as the file-not-found error, so callers can fall back.
func ReadAddr() (string, error) {
	p, err := addrPath()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// RemoveAddr deletes the bound-address file; a missing file is not an error.
func RemoveAddr() error {
	p, err := addrPath()
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("sessiontoken: remove address: %w", err)
	}
	return nil
}

// ResolveAddr returns the tray's bound address when its file exists and is
// non-empty, else whatever fallback (the config.yaml address) returns. The
// fallback is the only case where a client may dial an address the tray did
// not record, i.e. no tray has written one.
func ResolveAddr(fallback func() (string, error)) (string, error) {
	if addr, err := ReadAddr(); err == nil && addr != "" {
		return addr, nil
	}
	return fallback()
}

func addrPath() (string, error) {
	logPath, err := agentlog.Path()
	if err != nil {
		return "", fmt.Errorf("sessiontoken: locate directory: %w", err)
	}
	return filepath.Join(filepath.Dir(logPath), AddrFileName), nil
}

// IsLoopbackAddr reports whether addr is a host:port naming this machine
// (localhost or a loopback IP). Clients check it before sending the session
// token to a dial target read from status.addr.
func IsLoopbackAddr(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || port == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
