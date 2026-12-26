// Command branchdam-agent is the workstation agent for branchDAM (phase 10
// of the original spec). Subcommands landed so far: `preflight` (M0),
// `luminar-sync` (M4), `ingest` (M1's headless ingest-core driver, plus
// `-offline` for M2's offline queue), `queue-drain` (M2, drains queue.db on
// reconnect), `prune` (branchdam#230-adjacent -- deletes an offline-ingested
// file's LocalEditRoot mirror once the server confirms the Tier-3 copy is
// live and hash-verified; see internal/config.PruneConfig's doc comment for
// scope), `release` (the same kind of removal for a chosen folder or files;
// internal/release), `tray` (M1's tray shell, issue #3 -- a thin driver over
// the same internal/ingest.Engine `ingest` uses; see internal/tray's doc
// comment), and `update` (the headless equivalent of the tray's
// "Install and restart" menu item, for hosts that never run a tray; see
// internal/selfupdate's doc comment), and `mcp` (stdio MCP server for the
// local queue, config and preflight; read-only), and `applephotos-sync`
// (links Apple Photos edits to their originals, and Live Photo video halves
// to their stills, by content hash; see
// docs/apple-photos-library.md). See docs/roadmap.md in the
// branchdam repo and this repo's AGENTS.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path"
	"runtime"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
)

// version is stamped at build time via -ldflags "-X main.version=...";
// defaults to "dev" for local builds.
var version = "dev"

func main() {
	executable, _ := os.Executable()
	os.Exit(run(effectiveLaunchArgs(runtime.GOOS, executable, os.Args[1:])))
}

// effectiveLaunchArgs gives desktop packages the subcommand their native
// launchers cannot supply. A bare console binary deliberately keeps the CLI's
// no-argument usage error; only the dedicated Windows GUI binary and a binary
// inside a macOS application bundle default to the tray.
//
// A deep-link launch (OS protocol association hands the process a bare
// branchdam:// URL) is the ONE case rewritten to "pair". This is the Windows/
// Linux path: on macOS LaunchServices does NOT put the URL in argv, it sends
// a GetURL Apple Event that internal/tray handles in-process (openurl_darwin.*).
// The darwin "-psn_0_..." tolerance only covers a manual
// `open -a ... --args`. The rewrite applies when those argv carry no
// subcommand of their own. Anything else -- including an explicit
// "pair -config <path> <url>" invocation, whose FlagSet parses the URL as a
// positional arg natively -- passes through untouched, so a stray URL can
// never hijack another subcommand (e.g. "tray <url>") and real CLI flags
// are never silently dropped.
func effectiveLaunchArgs(goos, executable string, args []string) []string {
	if url, ok := bareDeepLinkArgs(goos, args); ok {
		// "-deeplink" marks an OS handoff (a web page can trigger one), which
		// must be operator-confirmed -- see runDeepLinkPair. An explicit
		// `pair <url>` typed in a terminal is deliberate and stays prompt-free.
		return []string{"pair", "-deeplink", url}
	}
	if len(args) != 0 {
		return args
	}

	normalized := strings.ReplaceAll(executable, `\`, "/")
	base := path.Base(normalized)
	switch goos {
	case "windows":
		if strings.EqualFold(base, "branchdam-agent-tray.exe") {
			return []string{"tray"}
		}
	case "darwin":
		if base == "branchdam-agent" && strings.HasSuffix(path.Dir(normalized), ".app/Contents/MacOS") {
			return []string{"tray"}
		}
	}
	return args
}

// bareDeepLinkArgs reports whether args are exactly a deep-link launch: one
// branchdam:// URL plus nothing but optional darwin LaunchServices noise
// ("-psn_0_..."). Any other argument (a subcommand, a flag, a second URL)
// means the operator's own invocation and must NOT be rewritten -- the deep
// link is only ever OS-generated, and it never carries anything but the URL.
func bareDeepLinkArgs(goos string, args []string) (string, bool) {
	var url string
	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, "branchdam://"):
			if url != "" {
				return "", false // two URLs -- not an OS handoff.
			}
			url = arg
		case goos == "darwin" && strings.HasPrefix(arg, "-psn_"):
			// LaunchServices-process serial number; ignorable noise.
		default:
			return "", false
		}
	}
	return url, url != ""
}

func run(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}

	switch args[0] {
	case "preflight":
		return runPreflightCmd(args[1:])
	case "luminar-sync":
		return runLuminarSyncCmd(args[1:])
	case "applephotos-sync":
		return runApplePhotosSyncCmd(args[1:])
	case "ingest":
		return runIngestCmd(args[1:])
	case "queue-drain":
		return runQueueDrainCmd(args[1:])
	case "prune":
		return runPruneCmd(args[1:])
	case "release":
		return runReleaseCmd(args[1:])
	case "resort":
		return runResortCmd(args[1:])
	case "resolve-hook":
		return runResolveHookCmd(args[1:])
	case "tray":
		return runTrayCmd(args[1:])
	case "update":
		return runUpdateCmd(args[1:])
	case "init":
		return runInitCmd(args[1:])
	case "pair":
		return runPairCmd(args[1:])
	case "mcp":
		return runMCPCmd(args[1:])
	case "-read-args":
		return runReadArgsCmd(args[1:])
	case "dialog":
		// Hidden -- see dialog.go's doc comment. Deliberately absent from
		// usage() below: this exists only to be re-exec'd by this same
		// binary, never invoked directly by an operator.
		return runDialogCmd(args[1:], realDialogFuncs)
	case "-h", "--help", "help":
		usage()
		return 0
	case "-version", "--version", "version":
		fmt.Println(version)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "branchdam-agent: unknown subcommand %q\n\n", args[0])
		usage()
		return 2
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: branchdam-agent <subcommand> [flags]")
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "subcommands:")
	fmt.Fprintln(os.Stderr, "  preflight     check server connectivity, exiftool, and path mappings")
	fmt.Fprintln(os.Stderr, "  luminar-sync  read a Luminar Neo catalog and emit EVENT_EDGE_ATTACHED for filename-inferred edit->source pairs")
	fmt.Fprintln(os.Stderr, "  applephotos-sync  read an Apple Photos library and link each edited photo's render to its original and each Live Photo's video to its still (needs Full Disk Access)")
	fmt.Fprintln(os.Stderr, "  ingest        ingest a card's contents: dual-copy verified write + submit (-offline for issue #4's offline queue flow)")
	fmt.Fprintln(os.Stderr, "  queue-drain   drain queue.db on reconnect: submit queued events, copy archive bytes, rebase to Tier-3")
	fmt.Fprintln(os.Stderr, "  prune         delete offline-ingested files' LocalEditRoot mirror once the server confirms them verified (-dry-run to preview)")
	fmt.Fprintln(os.Stderr, "  resort        re-sort local edit copies to the server's current paths: -root <dir> plans, -apply <plan.json> moves")
	fmt.Fprintln(os.Stderr, "  release       free space: remove local edit copies the server holds: [-dry-run] [-yes] <folder or file>...")
	fmt.Fprintln(os.Stderr, "  resolve-hook  detect or install DaVinci Resolve's render hook into its Scripts/Utility folder (-install; -dir to override autodetection)")
	fmt.Fprintln(os.Stderr, "  tray          run the tray-resident shell (windows/darwin only) over the same ingest core")
	fmt.Fprintln(os.Stderr, "  update        check for (and optionally apply) a newer release (-check, -yes; requires selfUpdate.enabled)")
	fmt.Fprintln(os.Stderr, "  init          write a starter config.yaml to get started (-force to overwrite an existing one)")
	fmt.Fprintln(os.Stderr, "  pair <url>    persist server.baseUrl + server.apiKey + agentId from a branchdam:// pairing URL")
	fmt.Fprintln(os.Stderr, "  mcp           stdio MCP server: read-only queue, config, and preflight tools")
	fmt.Fprintln(os.Stderr, "  -read-args    re-exec from a JSON sidecar (used by autostart, not for direct use)")
	fmt.Fprintln(os.Stderr, "  version       print the agent's own version")
}

func runPreflightCmd(args []string) int {
	fs := flag.NewFlagSet("preflight", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to config file (default: ./config.yaml if present, else the per-user config directory)")
	timeout := fs.Duration("timeout", 10*time.Second, "server request timeout")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	start := time.Now()

	resolvedPath, err := config.ResolvePath(*configPath)
	if err != nil {
		fmt.Printf("branchdam-agent preflight\n=========================\n[FAIL] resolve config path: %v\n", err)
		return 1
	}

	cfg, err := config.Load(resolvedPath)
	if err != nil {
		fmt.Printf("branchdam-agent preflight\n=========================\n[FAIL] load config %q: %v\n", resolvedPath, err)
		return 1
	}

	var client helloCaller
	if cfg.Server.APIKey != "" {
		client = branchdam.New(cfg.Server.BaseURL, cfg.Server.APIKey)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	checks, ok := runPreflightChecks(ctx, cfg, client, defaultLookPath, defaultRunVersion)
	printPreflightReport(os.Stdout, resolvedPath, checks, ok, time.Since(start))

	if !ok {
		return 1
	}
	return 0
}
