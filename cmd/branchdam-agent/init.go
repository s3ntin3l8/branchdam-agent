package main

import (
	"bytes"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
)

// starterConfigYAML is written by both `init` and the tray's first-run
// bootstrap (tray.go). Deliberately not config.example.yaml -- that
// file's ${VAR} placeholders would immediately trip config.Validate's
// unexpanded-placeholder check, which exists to catch a real
// misconfiguration, not a freshly bootstrapped one. The one placeholder
// written is ${USER} in the Linux cardRoots default, and only where USER
// is set (see starterConfigFor).
//
//go:embed assets/config.starter.yaml
var starterConfigYAML []byte

// runInitCmd implements `branchdam-agent init`: the headless half of
// issue #30's "works out of the box" -- writes a starter config.yaml so an
// operator (or a script, or an SSH session with no display) has something
// to edit instead of hand-authoring one from
// scratch or copying config.example.yaml and fighting its ${VAR}
// placeholders. Resolves the same way every other subcommand's -config
// flag does (config.ResolvePath), so running `init` with no flags in an
// empty directory writes to the per-user config directory, matching where
// a later flagless `tray`/`preflight` run will look for it.
func runInitCmd(args []string) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to write config file to (default: ./config.yaml if present, else the per-user config directory)")
	force := fs.Bool("force", false, "overwrite an existing config file")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	path, err := config.ResolvePath(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent init: resolve config path: %v\n", err)
		return 1
	}

	if !*force {
		if _, statErr := os.Stat(path); statErr == nil {
			fmt.Fprintf(os.Stderr, "branchdam-agent init: %s already exists -- use -force to overwrite\n", path)
			return 1
		}
	}

	if err := writeStarterConfig(path); err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent init: %v\n", err)
		return 1
	}

	fmt.Printf("branchdam-agent init: wrote a starter config to %s\n\n", path)
	fmt.Println("Next steps:")
	fmt.Println("  1. Set server.baseUrl and agentId, plus one of:")
	fmt.Println("       a. server.apiKey (>= 32 chars), for the shared-secret path; or")
	fmt.Println("       b. branchdam-agent pair <branchdam-url>, for Companion Pairing (recommended for new deployments).")
	fmt.Println("  2. Set ingest.localEditRoot to a real path. Cards upload to the server by default;")
	fmt.Println("     for NAS mode set ingest.uploadStream: false and ingest.archiveRoot, and add a")
	fmt.Println("     pathMappings entry covering ingest.archiveRoot.")
	fmt.Printf("  3. Run: branchdam-agent preflight -config %s\n", path)
	return 0
}

// starterCardRootsLine is the line of starterConfigYAML that
// starterConfigFor replaces. It has no line ending, so a CRLF checkout of
// the embedded file still matches.
const starterCardRootsLine = "  cardRoots: []"

// macOSCardRoots is the default card mount folder on macOS, shared by the
// first-run starter config and the one-time existing-install backfill.
const macOSCardRoots = "/Volumes"

// starterConfigFor returns the starter config for goos: starterConfigYAML
// with ingest.cardRoots set to the folders that OS mounts cards under.
// Windows keeps the empty list, since removable drives are polled
// directly. ${USER} is written literally; config.Load expands it. With
// USER unset or empty (a container, cron, a system unit) Linux keeps the
// empty list too: `pair` rejects an unexpanded placeholder.
func starterConfigFor(goos string) []byte {
	var roots string
	switch goos {
	case "darwin":
		roots = `["` + macOSCardRoots + `"]`
	case "linux":
		if os.Getenv("USER") == "" {
			return starterConfigYAML
		}
		roots = `["/media/${USER}", "/run/media/${USER}"]`
	default:
		return starterConfigYAML
	}
	return bytes.Replace(starterConfigYAML, []byte(starterCardRootsLine), []byte("  cardRoots: "+roots), 1)
}

// ensureStarterConfig is the tray's first-run bootstrap: it writes a
// starter config only when nothing exists at path.
func ensureStarterConfig(path string) error {
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	slog.Info("no config found, writing starter config", "path", path)
	return writeStarterConfig(path)
}

// writeStarterConfig creates path's parent directory (config.Load and
// config.DefaultPath deliberately never do this themselves -- see
// DefaultPath's doc comment) and writes this platform's starter config to
// it at mode 0600, matching config.Patch's policy: an operator who runs
// `init` and then hand-edits a real server.apiKey into the same file
// should never find it world-readable just because it started out with no
// secret in it.
func writeStarterConfig(path string) error {
	return writeStarterConfigFor(path, runtime.GOOS)
}

// writeStarterConfigFor is writeStarterConfig with the platform injected.
func writeStarterConfigFor(path, goos string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config directory %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, starterConfigFor(goos), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
