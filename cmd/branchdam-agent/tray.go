package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/hooks/resolve"
	"github.com/s3ntin3l8/branchdam-agent/internal/agentlog"
	"github.com/s3ntin3l8/branchdam-agent/internal/autostart"
	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/bundledexiftool"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/editinbox"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/protocolhandler"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
	"github.com/s3ntin3l8/branchdam-agent/internal/resolvehook"
	runtimeState "github.com/s3ntin3l8/branchdam-agent/internal/runtime"
	"github.com/s3ntin3l8/branchdam-agent/internal/sessiontoken"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
	"github.com/s3ntin3l8/branchdam-agent/internal/uiproc"
)

// trayDialogSetup constructs runTrayCmd's dialogRunner plus the resolved
// selfExe path relaunchSelf later needs. A package-level var -- like
// preflight.go's lookPathFunc/runVersionFunc indirections -- so tests never
// re-exec the actual test binary as `dialog ...`, which would spawn `go
// test`'s own binary with nonsense flags instead of a real
// branchdam-agent. selfDialogRunner("") already fails fast and safely when
// os.Executable errs, so production code needs no separate nil check.
var trayDialogSetup = func() (run dialogRunner, selfExe string, err error) {
	selfExe, err = os.Executable()
	return selfDialogRunner(selfExe), selfExe, err
}

// trayRun is an indirection so command wiring tests can exercise startup on
// native Windows/macOS runners without entering the process-global GUI event
// loop. Production always uses tray.Run.
var trayRun = tray.Run

// serveStatus is an indirection so tests can make the status server fail.
var serveStatus = (*tray.StatusServer).Serve

// trayGOOS is the platform used by tray startup helpers; tests override it
// to exercise macOS-only backfill behaviour on other runners.
var trayGOOS = runtime.GOOS

const (
	startOnLoginRegistrationFailed = "start-on-login registration failed"
	cardRootsBackfillMarker        = ".card-roots-backfilled"
)

// trayConfirm builds the destructive-action confirmation callback the
// tray's select loop (internal/tray/run_supported.go) hands each of the
// four gated click handlers. It re-execs `dialog -kind question
// -title <title> -message <body>` via run, and maps runDialogSubprocess's
// exit-code contract to the callback's bool: dialogExitOK (operator
// clicked OK / "Yes") -> true, dialogExitCanceled (Cancel / window
// close) -> false, anything else (the dialog subprocess failed to even
// render) -> false. The last is the "refuse rather than proceed"
// default: a misconfigured host (no display, no zenity backend) is
// exactly when a destructive action should NOT fire.
//
// The ctx parameter is accepted to match tray.Run's signature. run
// bounds the subprocess itself with dialogTimeout (5 minutes), which is
// deliberately NOT the bound the tray's GUI loop waits on: the gate
// (internal/tray/gate.go) runs this callback on its own goroutine under
// a much shorter confirmTimeout and refuses the action if it hasn't
// answered by then, so a wedged dialog backend can leave this
// subprocess to expire on its own without freezing the menu.
// Logging on the failed-render path is delegated to slog (no UI side
// effect) so the menu isn't disturbed mid-click.
func trayConfirm(run dialogRunner) func(ctx context.Context, title, body string) bool {
	return func(ctx context.Context, title, body string) bool {
		// Thread ctx through to the dialog subprocess so the gate's
		// 60s confirmTimeout actually tears down a wedged dialog
		// (Hermes review on #134). Without this, the dialog was bounded
		// only by the 5-minute dialogTimeout in runDialogSubprocess,
		// not by the gate's much shorter bound.
		_, exitCode, err := run(ctx, "-kind", "question", "-title", title, "-message", body)
		if err != nil {
			slog.Warn("destructive-action confirm dialog failed to render; refusing the action", "title", title, "err", err)
			return false
		}
		switch exitCode {
		case dialogExitOK:
			return true
		case dialogExitCanceled:
			return false
		default:
			slog.Warn("destructive-action confirm dialog returned unexpected exit; refusing the action", "title", title, "exit", exitCode)
			return false
		}
	}
}

// trayInPlacePrompt asks, after "Import from folder…" has picked a folder
// (upload mode only), whether to copy it into the local edit root as a card
// is or to upload it where it sits. Closing the question imports nothing,
// and so does a render failure: it is no answer.
func trayInPlacePrompt(run dialogRunner) tray.InPlaceChooser {
	return func(ctx context.Context, folder string) (inPlace, proceed bool) {
		_, exitCode, err := run(ctx, "-kind", "question", "-icon", "info",
			"-title", "branchDAM Agent",
			"-message", fmt.Sprintf("How should %s be imported?", filepath.Base(folder)),
			"-ok-label", "Copy into scratch and upload",
			"-extra-button", "Upload in place (keep files where they are)",
			"-cancel-label", "Cancel")
		if err != nil {
			slog.Warn("import from folder: the in-place question failed to render; importing nothing", "err", err)
			return false, false
		}
		switch exitCode {
		case dialogExitOK:
			return false, true
		case dialogExitExtraButton:
			return true, true
		}
		return false, false
	}
}

// trayLocalDeletePrompt asks "N local copies deleted. Also trash on
// server?" with Trash on server / Keep on server buttons. With review it
// also offers Hide and review, as a list: a question dialog has only two
// answers besides being closed. Closing the
// dialog (or a render failure) is no answer: the copies stay listed on the
// status page and the prompt returns later.
func trayLocalDeletePrompt(run dialogRunner) tray.LocalDeletePrompt {
	return func(ctx context.Context, n int, review bool) tray.LocalDeleteAnswer {
		noun := "copies"
		if n == 1 {
			noun = "copy"
		}
		if review {
			return chooseLocalDelete(ctx, run, fmt.Sprintf("%d local %s deleted. On the server:", n, noun))
		}
		_, exitCode, err := run(ctx, "-kind", "question", "-icon", "info",
			"-title", "branchDAM Agent",
			"-message", fmt.Sprintf("%d local %s deleted. Also trash on server?", n, noun),
			"-ok-label", "Trash on server", "-extra-button", "Keep on server", "-cancel-label", "Decide later")
		if err != nil {
			slog.Warn("local deletions: prompt failed to render", "err", err)
			return tray.LocalDeleteLater
		}
		switch exitCode {
		case dialogExitOK:
			return tray.LocalDeleteTrash
		case dialogExitExtraButton:
			return tray.LocalDeleteKeep
		}
		return tray.LocalDeleteLater
	}
}

// The choices of the "ask" list dialog, offered when the server accepts
// scope review.
const (
	localDeleteTrashLabel  = "Trash on server"
	localDeleteKeepLabel   = "Keep on server"
	localDeleteReviewLabel = "Hide and review"
)

func chooseLocalDelete(ctx context.Context, run dialogRunner, message string) tray.LocalDeleteAnswer {
	out, exitCode, err := run(ctx, "-kind", "list", "-title", "branchDAM Agent", "-message", message,
		"-item", localDeleteTrashLabel, "-item", localDeleteKeepLabel, "-item", localDeleteReviewLabel,
		"-ok-label", "Send", "-cancel-label", "Decide later")
	if err != nil {
		slog.Warn("local deletions: prompt failed to render", "err", err)
		return tray.LocalDeleteLater
	}
	if exitCode != dialogExitOK {
		return tray.LocalDeleteLater
	}
	switch strings.TrimSpace(out) {
	case localDeleteTrashLabel:
		return tray.LocalDeleteTrash
	case localDeleteKeepLabel:
		return tray.LocalDeleteKeep
	case localDeleteReviewLabel:
		return tray.LocalDeleteReview
	}
	return tray.LocalDeleteLater
}

// trayResortPrompt asks the re-sort question with Move / Show plan / Cancel.
// Closing the dialog, or a render failure, is Cancel: nothing moves.
func trayResortPrompt(run dialogRunner) tray.ResortPrompt {
	return func(ctx context.Context, text string, allowShow bool) tray.ResortAnswer {
		args := []string{"-kind", "question", "-icon", "warning",
			"-title", "Re-sort scratch to match server",
			"-message", text,
			"-ok-label", "Move", "-cancel-label", "Cancel"}
		if allowShow {
			args = append(args, "-extra-button", "Show plan")
		}
		_, exitCode, err := run(ctx, args...)
		if err != nil {
			slog.Warn("re-sort: prompt failed to render; nothing moves", "err", err)
			return tray.ResortCancel
		}
		switch exitCode {
		case dialogExitOK:
			return tray.ResortMove
		case dialogExitExtraButton:
			return tray.ResortShowPlan
		}
		return tray.ResortCancel
	}
}

// trayIngestGate implements tray.IngestGate using dialogRunner (issue #79).
type trayIngestGate struct {
	dialog   dialogRunner
	settings *configSettings
	lookup   func(ctx context.Context, path string) (label, size, id string)
	// count pre-counts what an import would pick up, for the prompt text,
	// bounded by countTimeout.
	count        func(ctx context.Context, root string, allowed []string) (ingest.ImportableCounts, error)
	countTimeout time.Duration
	// hasDCIM picks the prompt title; it shares countTimeout.
	hasDCIM func(root string) bool
}

// cardCountTimeout bounds the pre-count shown in the card import prompt.
const cardCountTimeout = 3 * time.Second

func newTrayIngestGate(dialog dialogRunner, settings *configSettings) *trayIngestGate {
	return &trayIngestGate{
		dialog:   dialog,
		settings: settings,
		lookup:   lookupVolumeLabelAndSize,

		count:        ingest.CountImportable,
		countTimeout: cardCountTimeout,
		hasDCIM:      hasDCIMDir,
	}
}

func (g *trayIngestGate) Confirm(ctx context.Context, volumePath, volumeName string) (bool, error) {
	cfg := g.settings.currentConfig()
	baseName := filepath.Base(volumePath)

	// An entry naming the mount path needs no look at the volume.
	if matchesAutoImportPath(cfg.Ingest.AutoImportPaths, volumePath, volumeName) {
		return true, nil
	}

	label, size, id := baseName, "", ""
	if g.lookup != nil {
		l, s, i := g.lookup(ctx, volumePath)
		if l != "" {
			label = l
		}
		size, id = s, i
	}
	if volumeName != "" && label == baseName {
		label = volumeName
	}
	if matchesAutoImportVolume(cfg.Ingest.AutoImportPaths, label, id) {
		return true, nil
	}

	counts, dcim, err := g.inspectVolume(ctx, volumePath, cfg.Ingest.AllowedExtensions)
	title := "New drive detected"
	if dcim {
		title = "Camera card detected"
	}

	var msg string
	if err != nil {
		slog.Warn("could not count the volume's files for the import prompt", "volume", volumePath, "err", err)
		display := label
		if size != "" {
			display = fmt.Sprintf("%s (%s)", label, size)
		}
		msg = fmt.Sprintf("New volume detected: %s", display)
	} else {
		msg = importPromptMessage(label, counts, cfg)
	}

	_, exitCode, err := g.dialog(ctx,
		"-kind", "question",
		"-icon", "info",
		"-title", title,
		"-message", msg,
		"-ok-label", "Import",
		"-cancel-label", "Skip this time",
		"-extra-button", "Always auto-import",
	)
	if err != nil {
		slog.Warn("ingest confirm dialog failed to render; skipping ingest", "volume", volumePath, "err", err)
		return false, err
	}

	switch exitCode {
	case dialogExitOK:
		return true, nil
	case dialogExitExtraButton:
		// Always auto-import: remember the volume in ingest.autoImportPaths.
		entry := volumePath
		if isDriveRoot(volumePath) {
			if id == "" {
				// Storing the letter would cover whatever mounts there next.
				slog.Warn("the volume has no readable serial number; not remembering it for auto-import", "volume", volumePath)
				return true, nil
			}
			entry = volumeIDEntry(id, label)
		}
		newPaths := append([]string(nil), cfg.Ingest.AutoImportPaths...)
		if !slices.Contains(newPaths, entry) {
			newPaths = append(newPaths, entry)
		}
		if err := g.settings.SetStringSlice("ingest.autoImportPaths", newPaths); err != nil {
			slog.Warn("failed to persist auto-import path", "path", entry, "err", err)
		}
		return true, nil
	case dialogExitCanceled:
		return false, nil
	default:
		slog.Warn("ingest confirm dialog returned unexpected exit; skipping ingest", "volume", volumePath, "exit", exitCode)
		return false, fmt.Errorf("dialog exit %d", exitCode)
	}
}

// inspectVolume runs g.hasDCIM and g.count under g.countTimeout. Each has its
// own goroutine: a stat or directory read stalled on a bad card cannot be
// interrupted, and must neither hold back the prompt nor keep the other from
// running. dcim is false if the check had not answered in time.
func (g *trayIngestGate) inspectVolume(ctx context.Context, root string, allowed []string) (counts ingest.ImportableCounts, dcim bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, g.countTimeout)
	defer cancel()

	type result struct {
		counts ingest.ImportableCounts
		err    error
	}
	dcimFound := make(chan bool, 1)
	done := make(chan result, 1)
	go func() {
		dcimFound <- g.hasDCIM(root)
	}()
	go func() {
		c, err := g.count(ctx, root, allowed)
		done <- result{c, err}
	}()
	select {
	case r := <-done:
		counts, err = r.counts, r.err
	case <-ctx.Done():
		err = ctx.Err()
	}
	select {
	case dcim = <-dcimFound:
	case <-ctx.Done():
		// Keep an answer that is already there.
		select {
		case dcim = <-dcimFound:
		default:
		}
	}
	return counts, dcim, err
}

func hasDCIMDir(root string) bool {
	st, err := os.Stat(filepath.Join(root, "DCIM"))
	return err == nil && st.IsDir()
}

// importPromptMessage describes what an import of the volume would pick up
// and where it would go.
func importPromptMessage(label string, counts ingest.ImportableCounts, cfg config.Config) string {
	var msg string
	switch {
	case counts.Files == 0:
		msg = label + " — No photos or videos found."
	case counts.Photos+counts.Videos == 0:
		// Extension-less names and sidecars are still imported.
		msg = fmt.Sprintf("%s — No photos or videos found (%s).", label, plural(counts.Files, "other file"))
	default:
		msg = fmt.Sprintf("%s — %s, %s (%s), %s.",
			label,
			plural(counts.Photos, "photo"),
			plural(counts.Videos, "video"),
			formatByteSize(uint64(counts.Bytes)),
			formatDateRange(counts.Oldest, counts.Newest))
	}

	var dests []string
	if cfg.Ingest.EffectiveUploadStream() {
		// Host only: the base URL may carry credentials.
		if u, err := url.Parse(cfg.Server.BaseURL); err == nil && u.Host != "" {
			dests = append(dests, u.Host)
		}
	} else if cfg.Ingest.ArchiveRoot != "" {
		dests = append(dests, cfg.Ingest.ArchiveRoot)
	}
	if cfg.Ingest.LocalEditRoot != "" {
		dests = append(dests, cfg.Ingest.LocalEditRoot)
	}
	if len(dests) > 0 {
		msg += " Imports to " + strings.Join(dests, " and ") + "."
	}
	return msg
}

func plural(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}

// formatDateRange renders oldest..newest in local time, naming the year once
// when both ends share it.
func formatDateRange(oldest, newest time.Time) string {
	oldest, newest = oldest.Local(), newest.Local()
	const full = "2 Jan 2006"
	switch {
	case oldest.Format(full) == newest.Format(full):
		return newest.Format(full)
	case oldest.Year() == newest.Year():
		return oldest.Format("2 Jan") + " – " + newest.Format(full)
	}
	return oldest.Format(full) + " – " + newest.Format(full)
}

func lookupVolumeLabelAndSize(ctx context.Context, path string) (label, sizeStr, id string) {
	label = filepath.Base(path)
	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	switch runtime.GOOS {
	case "windows":
		// An unlabelled volume keeps the path as its label.
		l, serial := windowsVolumeInfo(ctx, path)
		if l != "" {
			label = l
		}
		id = serial
	case "darwin":
		out, err := exec.CommandContext(ctx, "diskutil", "info", path).Output()
		if err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "Volume Name:") {
					val := strings.TrimSpace(strings.TrimPrefix(line, "Volume Name:"))
					if val != "" && val != "Not applicable (no filesystem)" {
						label = val
					}
				}
				if strings.HasPrefix(line, "Total Size:") || strings.HasPrefix(line, "Volume Total Space:") {
					parts := strings.Split(line, ":")
					if len(parts) >= 2 {
						sizePart := strings.TrimSpace(parts[1])
						if idx := strings.Index(sizePart, "("); idx > 0 {
							sizeStr = strings.TrimSpace(sizePart[:idx])
						}
					}
				}
			}
		}
	case "linux":
		if lblOut, err := exec.CommandContext(ctx, "findmnt", "-n", "-o", "LABEL", path).Output(); err == nil {
			if l := strings.TrimSpace(string(lblOut)); l != "" {
				label = l
			}
		}
		if label == filepath.Base(path) {
			devPath := path
			if srcOut, err := exec.CommandContext(ctx, "findmnt", "-n", "-o", "SOURCE", path).Output(); err == nil {
				if s := strings.TrimSpace(string(srcOut)); s != "" {
					devPath = s
				}
			}
			out, err := exec.CommandContext(ctx, "lsblk", "-no", "LABEL", devPath).Output()
			if err == nil {
				if l := strings.TrimSpace(string(out)); l != "" {
					label = l
				}
			}
		}
		dfOut, err := exec.CommandContext(ctx, "df", "-Pk", path).Output()
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(dfOut)), "\n")
			if len(lines) >= 2 {
				fields := strings.Fields(lines[1])
				if len(fields) >= 2 {
					if kbytes, err := strconv.ParseUint(fields[1], 10, 64); err == nil && kbytes > 0 {
						sizeStr = formatByteSize(kbytes * 1024)
					}
				}
			}
		}
	}
	return label, sizeStr, id
}

func formatByteSize(bytes uint64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := uint64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	val := float64(bytes) / float64(div)
	unitStr := []string{"KB", "MB", "GB", "TB", "PB"}[exp]
	if val >= 10 || float64(int(val)) == val {
		return fmt.Sprintf("%.0f %s", val, unitStr)
	}
	return fmt.Sprintf("%.1f %s", val, unitStr)
}

// trayPickDirectory builds the directory picker callback for the tray's
// "Import from folder…" action (issue #80). It re-execs `dialog -kind directory
// -title <title>` via run, returning the selected path on success, or an error
// if the operator dismissed the dialog (dialogExitCanceled) or if it failed to render.
func trayPickDirectory(run dialogRunner) func(ctx context.Context, title string) (string, error) {
	return func(ctx context.Context, title string) (string, error) {
		out, exitCode, err := run(ctx, "-kind", "directory", "-title", title)
		if err != nil {
			return "", err
		}
		if exitCode != dialogExitOK {
			return "", errors.New("directory picker dismissed or failed")
		}
		return strings.TrimSpace(out), nil
	}
}

// trayPickDirectoryFrom is trayPickDirectory with the picker opened at start.
func trayPickDirectoryFrom(ctx context.Context, run dialogRunner, title, start string) (string, error) {
	args := []string{"-kind", "directory", "-title", title}
	if start != "" {
		args = append(args, "-default", start)
	}
	out, exitCode, err := run(ctx, args...)
	if err != nil {
		return "", err
	}
	if exitCode != dialogExitOK {
		return "", errors.New("directory picker dismissed or failed")
	}
	return strings.TrimSpace(out), nil
}

// trayNotifyOS builds the OS notification callback the tray uses to show
// toast/bubble notifications (e.g. "Already ingesting this path"). It re-execs
// `dialog -kind notify -title <title> -message <message>` via run.
func trayNotifyOS(run dialogRunner) func(ctx context.Context, title, message string) {
	return func(ctx context.Context, title, message string) {
		_, _, _ = run(ctx, "-kind", "notify", "-title", title, "-message", message)
	}
}

// ensureCardRootsDefault backfills ingest.cardRoots to [macOSCardRoots] once on
// existing macOS installs where it is absent or empty, so card auto-detection
// works after upgrading from pre-1.24.0 starter configs. It returns true when
// config.yaml was modified. Any read, patch, or marker error is logged and
// ignored so it never blocks tray startup.
//
// Ordering: this must run before config.Load, newConfigSettings, and
// tray.NewRunner so the detector and the settings RestartRequired baseline are
// both built from the backfilled roots (moving it after config.Load would
// leave the detector with empty roots while RestartRequired reports
// ingest.cardRoots).
//
// Side effects: writing through config.Patch rewrites config.yaml at mode
// 0600 (a 0644 hand-edited config becomes 0600) and collapses blank lines
// between top-level sections.
func ensureCardRootsDefault(configPath string) bool {
	return ensureCardRootsDefaultFor(configPath, trayGOOS)
}

func ensureCardRootsDefaultFor(configPath, goos string) bool {
	if goos != "darwin" {
		return false
	}

	markerPath := filepath.Join(filepath.Dir(configPath), cardRootsBackfillMarker)
	if _, err := os.Stat(markerPath); err == nil {
		return false
	} else if !errors.Is(err, os.ErrNotExist) {
		slog.Warn("could not stat card-roots backfill marker; skipping backfill", "path", markerPath, "err", err)
		return false
	}

	cfg, err := config.LoadUnexpanded(configPath)
	if err != nil {
		slog.Warn("could not read config for card-roots backfill; skipping", "path", configPath, "err", err)
		return false
	}

	changed := false
	if len(cfg.Ingest.CardRoots) == 0 {
		if err := config.Patch(configPath, map[string]any{
			"ingest.cardRoots": []string{macOSCardRoots},
		}); err != nil {
			slog.Warn("failed to backfill default macOS card mount folder", "path", configPath, "err", err)
			return false
		}
		changed = true
	}

	if err := os.WriteFile(markerPath, []byte("1\n"), 0o600); err != nil {
		slog.Warn("failed to write card-roots backfill marker", "path", markerPath, "err", err)
	}
	return changed
}

// runTrayCmd implements `branchdam-agent tray -config <path>`: the
// tray-resident shell around internal/ingest.Engine (issue #3). It drives
// the exact same Engine.IngestCard code path runIngestCmd (ingest.go) does
// -- neither one duplicates ingest logic, both are thin callers. On any
// platform other than windows/darwin, tray.Run returns tray.ErrUnsupported
// immediately; this is reported as a normal (non-zero-exit) error, not a
// panic, since a Linux workstation is a legitimate place to run this
// binary for its headless subcommands.
//
// Every failure path below goes through fail(), not a bare
// fmt.Fprintf(os.Stderr, ...): a `-H windowsgui`-linked tray.exe has no
// console for stderr to reach, and a macOS .app launched by launchd has
// none either -- see issue #30. fail() logs (agentlog, both stderr and the
// durable log file), and shows a best-effort error dialog naming the log
// path, before returning the exit code that failure has always used.
func runTrayCmd(args []string) int {
	fs := flag.NewFlagSet("tray", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to config file (default: ./config.yaml if present, else the per-user config directory)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	dialog, selfExe, exeErr := trayDialogSetup()

	logPath, closeLog, logErr := agentlog.Setup()
	defer func() { _ = closeLog() }()
	if logErr != nil {
		// Non-fatal: agentlog.Setup already fell back to an stderr-only
		// default logger. A tray that can't write its own log file should
		// still try to run rather than refuse to start entirely.
		slog.Warn("could not set up durable logging", "err", logErr)
	}
	if exeErr != nil {
		slog.Warn("could not resolve own executable path; startup-error dialogs are disabled", "err", exeErr)
	}

	fail := func(format string, a ...any) int {
		msg := fmt.Sprintf(format, a...)
		slog.Error(msg)
		notifyStartupFailure(dialog, msg, logPath)
		return 1
	}

	resolvedPath, err := config.ResolvePath(*configPath)
	if err != nil {
		return fail("resolve config path: %v", err)
	}
	xmpConfigPath = resolvedPath

	// First-run: if no config file exists, write a starter config so
	// the tray can start and the user can configure via Settings.
	if err := ensureStarterConfig(resolvedPath); err != nil {
		return fail("write starter config: %v", err)
	}

	if ensureCardRootsDefault(resolvedPath) {
		slog.Info("enabled default macOS card mount folder", "path", resolvedPath, "cardRoots", []string{macOSCardRoots})
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			trayNotifyOS(dialog)(
				ctx,
				"Card auto-detection enabled",
				fmt.Sprintf("New cards and drives under %s will now be offered for import (already-mounted disks and shares are offered once on startup). To turn this off, clear %s in Settings -> Storage -> Card mount folders.", macOSCardRoots, macOSCardRoots),
			)
		}()
	}

	cfg, err := config.Load(resolvedPath)
	if err != nil {
		return fail("load config %q: %v", resolvedPath, err)
	}
	// Catches the unexpanded-${VAR}-placeholder footgun (see
	// config.Validate's doc comment): a server.*-prefixed problem is
	// fatal (it would otherwise surface as a confusing auth failure
	// once ingest actually tries to talk to the server), anything else
	// is advisory.
	for _, p := range cfg.Validate() {
		if p.Advisory() {
			slog.Warn("config problem", "field", agentlog.Sanitize(p.Field), "message", agentlog.Sanitize(p.Message))
			continue
		}
		if strings.HasPrefix(p.Field, "server.") {
			return fail("config problem: %s", p)
		}
		slog.Warn("config problem", "field", agentlog.Sanitize(p.Field), "message", agentlog.Sanitize(p.Message))
	}
	if err := tier0Problem(cfg); err != nil {
		return fail("%v", err)
	}

	// Listen (not ListenAndServe) comes before the handshake, queue.db, the
	// timers, session-token generation and login-item registration, so the
	// bind itself is this tray's single-instance guard: a second tray
	// process (including one a KeepAlive=false LaunchAgent's RunAtLoad might
	// start while a self-update relaunch is still spinning up its own status
	// server) fails here, before any of those. Log setup and the first-run
	// config writes above have already happened. The status sources are
	// wired below, before Serve.
	statusSrv := tray.NewStatusServer(cfg.Tray.StatusAddrOrDefault(), nil, nil, version)
	statusLn, err := statusSrv.Listen()
	if err != nil {
		return fail("cannot bind %s (another branchdam-agent tray may already be running): %v", statusSrv.Addr, err)
	}
	// Serve's shutdown closes the listener too; this covers any return that
	// never gets that far.
	defer func() { _ = statusLn.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Create the client and handshake if the server side is configured
	// (issue #86); see resolveServerConfig's doc comment for why the
	// handshake always runs, even on a fresh install with an incomplete
	// config.
	client, missingFields, serverLocations := resolveServerConfig(ctx, &cfg, resolvedPath, 5*time.Second, "")
	configIncomplete := len(missingFields) > 0
	if configIncomplete {
		slog.Info("config incomplete, tray will start in setup mode", "missing", missingFields)
	}

	engine := ingest.NewEngine(client, cfg.AgentID, cfg.Ingest, cfg.PathMappings)
	runner := tray.NewRunner(engine, cfg.Ingest.CardRoots, cfg.Ingest.LocalEditRoot)
	// A config reload (configSettings.reload) swaps in a replacement
	// engine via runner.Reconfigure, which closes the engine it replaces;
	// this closes whichever engine is current when the tray exits.
	defer runner.CloseIngester()
	runner.SetConfigIncomplete(configIncomplete, missingFields)
	runner.SetArchiveRoot(cfg.Ingest.ArchiveRoot)
	runner.SetArchiveProber(func(pctx context.Context, root string) (bool, ingest.HoldReason) {
		return probeArchive(pctx, root, client, cfg.Ingest.EffectiveUploadStream())
	})
	runner.SetUploadMode(cfg.Ingest.EffectiveUploadStream())
	runner.SetInPlaceChooser(trayInPlacePrompt(dialog))
	runner.SetOfflineFallback(offlineFallback(cfg))

	// Server reachability check ("Test connection" / the status page's
	// Server card), wired unconditionally and independent of the offline
	// queue below -- see helloProbe's own doc comment for why the status
	// page's Server pill must not depend on offline.queueDbPath being
	// configured at all (the bug this exists to fix: "unknown -- never
	// drained" persisting forever on an otherwise-complete config with no
	// offline queue). serverConfigured mirrors resolveServerConfig's own
	// gate -- a probe is never dialed against the dummy client that
	// function builds while server.baseUrl/apiKey/agentId are incomplete.
	registerServerProbe(runner, client, serverConfigured(cfg))
	// startPeriodic has no leading tick (its own doc comment), so fire one
	// probe pass right away too -- otherwise the Server card would show
	// "not checked" for a full serverProbeInterval after every tray
	// startup, even on a fully-configured install.
	go runner.TriggerServerProbe(ctx)
	go startPeriodic(ctx, serverProbeInterval, serverProbeTimeout, func(pctx context.Context) {
		runner.TriggerServerProbe(pctx)
	})

	// Scratch-storage/prune telemetry (POST /api/v1/agent/telemetry): its
	// own timer goroutine, never the menu loop. One pass shortly after
	// startup (startPeriodic has no leading tick) so the server's Storage
	// Health card is populated without waiting a full interval; that first
	// pass is skipped like any other while paused or not configured, and
	// waits (bounded) for the first disk-usage reading -- see
	// runStartupTelemetryPass.
	registerTelemetry(runner, client, cfg)
	registerImportReporter(runner, client, cfg)
	registerVersionCheck(runner, client, cfg)
	go runStartupTelemetryPass(ctx, runner, startupUsageWait)
	go startPeriodic(ctx, telemetryInterval, telemetryTimeout, func(pctx context.Context) {
		runTelemetryPass(pctx, runner)
	})

	runner.SetErrorNotifier(func(title, message string) {
		go func() {
			if dialog != nil {
				_, _, _ = dialog(context.Background(), "-kind", "error", "-title", title, "-message", message)
			}
		}()
	})

	// Runtime state persistence (issue #149): see
	// wireRuntimeStatePersistence below for the full contract.
	lastSyncAt := wireRuntimeStatePersistence(runner)

	settings := newConfigSettings(resolvedPath, cfg, runner)
	settings.SetServerLocations(serverLocations)
	settings.SetServerClient(client)
	settings.lifetime = ctx

	// Integration syncers (issue #57): started unconditionally, unlike the
	// conditional prune timer below -- an integration can be enabled from
	// a later PR's Settings menu at any time the tray is running, which is
	// the entire point of startPeriodicVar re-reading its interval live
	// via settings.currentConfig() rather than a value captured once here.
	// TriggerSync's own ran=false for an unregistered/disabled ID is what
	// makes a check tick with nothing configured a free no-op.
	syncers, resolveSyncer := buildIntegrationDeps(cfg, client)
	runner.SetIntegrationSyncers(syncers)
	if resolveSyncer != nil {
		wireResolveSyncer(runner, resolveSyncer)
	}
	for _, b := range integrationBuilders {
		id, interval := b.ID, b.Interval
		go startPeriodicVar(ctx, integrationSyncCheckInterval, func() time.Duration {
			return interval(settings.currentConfig())
		}, b.passTimeout(), lastSyncAt[string(id)], func(pctx context.Context) {
			runner.TriggerSync(pctx, id)
		})
	}

	// Resolve render-hook installer (issue #60): registered unconditionally,
	// same rationale as the integration syncers above -- the tray never
	// gates registration on whether the hook is already installed. Unlike a
	// sync pass, hook state is never recomputed on a timer -- see
	// HookState's own doc comment for why a live Detect on every refresh
	// tick would reproduce the statusQueueReadTimeout hazard. Detect runs
	// exactly once here, at startup; the only other place it runs again is
	// inside TriggerHookInstall, after a successful install, and from
	// settings.reload() when integrations.resolve.scriptsDir changes
	// (issue #154 / audit F-17: hook-state cache refresh after settings
	// change). The settings-reload seam calls SetResolveInstaller below
	// so reload() can re-Detect against a freshly reloaded scriptsDir and
	// seed Runner.hookState with the snapshot via Runner.RefreshHookState.
	resolveInstaller := &resolveHookInstaller{scriptsDir: cfg.Integrations.Resolve.ScriptsDir}
	runner.SetHookInstallers(map[tray.HookID]tray.HookInstaller{tray.HookResolve: resolveInstaller})
	settings.SetResolveInstaller(resolveInstaller)
	initialHookState := resolvehook.Detect(resolveHookCandidateDirs(cfg.Integrations.Resolve.ScriptsDir), resolve.FileName, resolve.SourceSHA256)
	runner.SetHookState(tray.HookResolve, tray.HookState{
		At:        time.Now(),
		Dir:       initialHookState.Dir,
		Path:      initialHookState.Path,
		Installed: initialHookState.Installed,
		UpToDate:  initialHookState.UpToDate,
	})

	// The offline queue (issue #32) is opt-in the same way `queue-drain`/
	// `prune` already are: a nil QueueReader/Drainer/Pruner is Runner's
	// honest "not configured" signal (see tray.QueueStatus's doc comment),
	// never an error. Opening queue.db here means the tray -- not
	// `queue-drain -watch` -- is now the single long-running process that
	// writes it; see docs/offline-queue.md's single-writer note.
	var queueStore *queue.Store
	if qPath := cfg.QueueDBPath(); qPath != "" {
		var qErr error
		queueStore, qErr = openQueueDB(qPath)
		if qErr != nil {
			slog.Warn("could not open offline queue db -- queue status and drain/prune timers are disabled this session", "path", qPath, "err", qErr)
			queueStore = nil
		} else {
			defer func() { _ = queueStore.Close() }()
			engine.Queue = queueStore
			engine.Tier0ContainerRoot = cfg.Offline.Tier0ContainerRoot
			settings.SetQueueStore(queueStore)

			deleteDefaults := &deleteDefaultHolder{}
			var drainer tray.Drainer = &queueDrainer{onNamingTemplate: settings.templateSink(cfg.Server.BaseURL), deleteDefault: deleteDefaults, client: client, store: queueStore, agentID: cfg.AgentID, archiveRoot: cfg.Ingest.ArchiveRoot, uploadCtx: ctx, uploadGate: runner.UploadGate, resumableMinBytes: cfg.Ingest.ResumableUploadMinBytes, preflightTimeoutSecs: cfg.Ingest.PreflightTimeoutSecs}
			var pruner tray.Pruner
			if cfg.Prune.Enabled {
				pruner = &queuePruner{client: client, store: queueStore, cfg: cfg}
			}
			runner.SetQueueDeps(&queueCountsReader{store: queueStore}, drainer, pruner)
			deletePrompt := trayLocalDeletePrompt(dialog)
			// Read before any drain or re-sort can start a move of its own.
			interrupted, err := queueStore.MovingLocalCopies(ctx)
			if err != nil {
				slog.Warn("could not read interrupted local copy moves", "err", err)
			}
			deleteDefaults.setInterrupted(interrupted)
			runner.SetLocalDeleteReporter(&localDeleteReporter{
				client: client, store: queueStore, agentID: cfg.AgentID, defaults: deleteDefaults,
				editRoot: func() string { return settings.currentConfig().Ingest.LocalEditRoot },
			}, deletePrompt)
			settings.SetLocalDeleteWiring(deleteDefaults, deletePrompt)

			// Two independent background loops, mirroring how
			// selfUpdateAgent.Run is already started below (go
			// updater.Run(ctx)) -- not wired into
			// internal/tray/run_supported.go's menu-refresh select loop at
			// all. TriggerDrain/TriggerPrune's own locking (drainMu /
			// Runner.gate via TryLockIdle) is what keeps a timer tick and
			// a menu click from ever racing each other into a double pass.
			// Started unconditionally, same rationale as the integration
			// syncers above: config can go from incomplete to complete at
			// any time the tray is running (via the Settings menu), and a
			// timer goroutine started only at startup would never notice.
			// TriggerDrain/TriggerPrune each check Runner.ConfigIncomplete
			// themselves and no-op (ran=false) while it's true -- see their
			// own doc comments -- so this never dials the dummy client.
			drainInterval := time.Duration(cfg.Offline.DrainIntervalSecsOrDefault()) * time.Second
			go startPeriodic(ctx, drainInterval, periodicPassTimeout, func(pctx context.Context) {
				runner.TriggerDrain(pctx)
			})
			// Deleted-copy detection stats every still-present local edit
			// copy and may hold the "also trash on server?" dialog open, so
			// it runs on its own slower loop: neither the 5s drain tick nor
			// the prune pass waits on it, and its timeout bounds the dialog.
			go startPeriodic(ctx, localDeleteSweepInterval, localDeleteSweepTimeout, func(pctx context.Context) {
				runner.TriggerLocalDeleteSweep(pctx)
			})
			if pruner != nil {
				pruneInterval := time.Duration(cfg.Prune.IntervalMinutesOrDefault()) * time.Minute
				go startPeriodic(ctx, pruneInterval, periodicPassTimeout, func(pctx context.Context) {
					runner.TriggerPrune(pctx)
				})
			}
		}
	}

	// Edit inbox folder (ingest.editInboxFolder): its own loop, always
	// running so the setting can be switched on at any time. It holds while
	// uploads are paused or metered (Runner.UploadGate).
	inbox := &editinbox.Watcher{Hold: runner.UploadGate, Notify: func(title, message string) {
		go func() {
			if dialog != nil {
				_, _, _ = dialog(context.Background(), "-kind", "notify", "-title", title, "-message", message)
			}
		}()
	}}
	settings.editInbox = inbox
	registerEditInbox(runner, inbox, client, cfg, queueStore)
	go inbox.Run(ctx, editinbox.DefaultInterval)

	// "Re-sort scratch to match server…": wired with or without a queue (a
	// nil queueStore just means no upload rows to hold back or relocate).
	runner.SetResorter(&trayResorter{settings: settings, store: queueStore, pick: func(ctx context.Context, title, start string) (string, error) {
		return trayPickDirectoryFrom(ctx, dialog, title, start)
	}}, trayResortPrompt(dialog), revealFile)

	runner.SetReleaser(&trayReleaser{settings: settings, store: queueStore})

	runner.SetDetectorInterval(time.Duration(cfg.Ingest.PollIntervalSecs) * time.Second)
	runner.SetDetectorSettle(time.Duration(cfg.Ingest.EffectiveSettleSecs()) * time.Second)
	runner.SetDetectorRequireDCIM(cfg.Ingest.RequireDCIM)
	runner.SetAutoEject(cfg.Ingest.AutoEject)
	runner.SetIngestGate(newTrayIngestGate(dialog, settings))
	runner.SetNotifier(func(title, message string) {
		go func() {
			_, _, _ = dialog(context.Background(), "-kind", "notify", "-title", title, "-message", message)
		}()
	})
	runner.SetPauseUploadOnMetered(cfg.Ingest.PauseUploadOnMetered)

	if cfg.Tray.StartOnLogin {
		if err := enableStartOnLogin(resolvedPath); err != nil {
			// Non-fatal: an operator who opted in still gets a working
			// tray this session, just without the login item registered.
			slog.Warn(startOnLoginRegistrationFailed, "err", err)
			writeStartOnLoginWarning(os.Stderr, err)
		}
	}

	updater := newSelfUpdateAgent(cfg, version)

	statusSrv.StatusFunc = func() tray.Status {
		return runner.Status(updater.StatusWithRollback())
	}
	statusSrv.SettingsFunc = settings.Snapshot
	statusSrv.Actions = runner
	statusSrv.Settings = settings
	statusSrv.Updates = updater
	updateApplier := &trayUpdateApplier{runner: runner, updater: updater}
	statusSrv.UpdateApply = updateApplier
	statusSrv.UpdateRollback = updateApplier
	statusSrv.PairConfirm = trayConfirm(dialog)
	statusSrv.PairNotify = trayNotifyOS(dialog)

	// A fresh token every tray start -- see sessiontoken.Generate's own doc
	// comment for why this is regenerated rather than persisted/reused.
	// Non-fatal on failure: the /api/* action routes fail closed (every
	// request rejected, since StatusServer.Token stays "") rather than the
	// whole tray refusing to start over a token file write error.
	if token, err := sessiontoken.Generate(); err != nil {
		slog.Warn("session token generation failed; loopback API actions disabled this session", "err", err)
	} else {
		statusSrv.Token = token
	}

	// Publish the address actually bound so the Settings window and MCP
	// server keep reaching this tray after tray.statusAddr is edited (that
	// key only takes effect on restart). Removed on clean shutdown.
	if statusSrv.Token != "" {
		if err := sessiontoken.WriteAddr(statusLn.Addr().String()); err != nil {
			slog.Warn("could not record the bound status address; clients fall back to config.yaml", "err", err)
		}
	}
	// Not a defer: a restart relaunches before this function returns, and
	// the successor's own file must not be removed by this process.
	removeBoundAddr := func() {
		if statusSrv.Token != "" {
			_ = sessiontoken.RemoveAddr()
		}
	}

	// Drop ExifTool version folders earlier self-updates left behind. After
	// the bind, so only the tray that owns this install does it; Cleanup's
	// lock keeps it clear of a CLI update running at the same time.
	if runtime.GOOS == "windows" && selfExe != "" {
		if err := bundledexiftool.Cleanup(filepath.Join(filepath.Dir(selfExe), bundledexiftool.Dir)); err != nil {
			slog.Info("could not remove every old ExifTool folder; retrying next start", "err", err)
		}
	}

	// Keep the branchdam:// protocol registration current (Windows): a
	// self-update replaces only the executables, so an install that predates
	// the installer's registration would otherwise keep a dead "Pair with
	// local agent" button. Non-fatal. Runs only after the status-server bind
	// above succeeds, so a second launch from a different binary path (which
	// exits on the bind failure) cannot flip the registration.
	if selfExe != "" {
		if err := protocolhandler.Register(selfExe); err != nil {
			slog.Warn("could not register the branchdam:// protocol handler", "err", err)
		}
	}

	var wg sync.WaitGroup
	var statusErr, trayErr error

	wg.Add(1)
	go func() {
		defer wg.Done()
		statusErr = serveStatus(statusSrv, ctx, statusLn)
	}()
	go updater.Run(ctx)

	slog.Info("tray started", "statusURL", statusSrv.StatusURL())
	fmt.Printf("branchdam-agent tray: JSON status at %s\n", statusSrv.StatusURL())

	// selfExe was resolved at the very top (trayDialogSetup), before
	// tray.Run -- and therefore before any in-place self-update swap --
	// ever runs; relaunchSelf's own doc comment requires that ordering.
	// exeErr is only checked as fatal here, matching where this check has
	// always lived: earlier failure paths above can proceed with a
	// disabled dialogRunner (selfDialogRunner("") fails safely), but
	// nothing after this point can relaunch without a real selfExe.
	if exeErr != nil {
		stop()
		wg.Wait()
		removeBoundAddr()
		return fail("resolve own executable: %v", exeErr)
	}

	if selfExe != "" {
		reloadUIOnVersionChange(ctx, resolvedPath, version, selfExe, trayUIReloader)
	}

	var outcome tray.Outcome
	// Destructive-action confirmation gate (issue #108 / E3 #S2-14):
	// tray.confirmDestructive (default true) gates the four destructive
	// menu items behind an OK/Cancel dialog. A disabled runner (selfExe
	// couldn't be resolved earlier) yields a trayConfirm that always
	// refuses -- which matches confirmDestructive=true's "refuse on
	// anything but a clean OK" behavior, so the disabled-dialog case
	// can't accidentally turn into a silent proceed.
	confirmDestructive := cfg.Tray.ConfirmDestructive
	outcome, trayErr = trayRun(ctx, runner, updater, settings, trayConfirm(dialog), confirmDestructive, trayPickDirectory(dialog), trayNotifyOS(dialog))
	stop() // make sure the status server's ctx.Done() fires even if tray.Run returned on its own (e.g. Quit clicked)
	wg.Wait()
	removeBoundAddr()

	if trayErr != nil {
		// tray.ErrUnsupported (any platform other than windows/darwin) is
		// reported the same way as any other tray error -- see this
		// function's doc comment for why that's a normal exit, not a
		// panic.
		if errors.Is(trayErr, tray.ErrUnsupported) {
			slog.Error("tray not supported on this platform", "err", trayErr)
			fmt.Fprintln(os.Stderr, trayErr)
			return 1
		}
		return fail("tray run failed: %v", trayErr)
	}
	// A pending restart comes first: the binary may already be swapped, and
	// failing here would leave no tray running.
	if statusErr != nil {
		if !outcome.RestartRequested {
			return fail("status server failed: %v", statusErr)
		}
		slog.Warn("status server failed; restarting anyway", "err", statusErr)
	}

	// The successor process cannot bind statusSrv.Addr until this
	// process's listener is fully released -- wg.Wait() above already
	// guarantees Serve returned and the listener is closed, which is what
	// makes relaunching here (rather than from inside tray.Run's select
	// loop) safe.
	if outcome.RestartRequested {
		// AppliedVersion is empty for a settings-driven restart (issue #31:
		// tray.statusAddr changed, not hot-reloadable -- see
		// Runner.Reconfigure's doc comment) as opposed to a successful
		// self-update or rollback (issue #33) -- RolledBack distinguishes
		// the latter two from each other.
		reason := "a settings change that requires a restart"
		switch {
		case outcome.RolledBack:
			reason = fmt.Sprintf("rolled back to %s", outcome.AppliedVersion)
		case outcome.AppliedVersion != "":
			reason = fmt.Sprintf("updated to %s", outcome.AppliedVersion)
		}
		slog.Info("restarting", "reason", reason)
		// The restart drops the updater's status, so say it where it stays.
		if warning := updater.Status().Warning; warning != "" && !outcome.RolledBack {
			nctx, ncancel := context.WithTimeout(context.Background(), 10*time.Second)
			trayNotifyOS(dialog)(nctx, "branchDAM Agent", warning)
			ncancel()
		}
		fmt.Printf("branchdam-agent tray: %s, restarting\n", reason)
		if err := relaunchSelf(selfExe, os.Args[1:]); err != nil {
			return fail("%s but failed to restart: %v", reason, err)
		}
	}

	return 0
}

func writeStartOnLoginWarning(w io.Writer, err error) {
	_, _ = fmt.Fprintf(w, "branchdam-agent tray: WARN: %s: %q\n", startOnLoginRegistrationFailed, err.Error())
}

// enableStartOnLogin registers this binary (with the same -config flag it
// was launched with) as a per-user login item. Best-effort by design --
// see internal/autostart's platform files for what "best-effort" means on
// each OS. configPath is resolved to an absolute path first: launchd and
// HKCU\...\Run both invoke the login item with an unspecified working
// directory, so a relative "-config config.yaml" (the flag's own default)
// would silently fail to find the file on next login.
func enableStartOnLogin(configPath string) error {
	execPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve own executable path: %w", err)
	}
	absConfigPath, err := filepath.Abs(configPath)
	if err != nil {
		return fmt.Errorf("resolve config path %q: %w", configPath, err)
	}
	return autostart.Enable(execPath, []string{"tray", "-config", absConfigPath})
}

const trayVersionFileName = ".tray-version"

type uiReloader struct {
	resolveUI func(execPath string) (string, error)
	listProcs func() ([]uiproc.Process, error)
	stopProc  func(ctx context.Context, pid int) error
	launchUI  func(uiPath string) error
}

var trayUIReloader = uiReloader{
	resolveUI: uiproc.ResolveUIBinaryPath,
	listProcs: uiproc.List,
	stopProc:  uiproc.StopAndWait,
	launchUI:  uiproc.Launch,
}

// reloadUIOnVersionChange stops any already-running sibling UI window when the
// tray's version differs from the one recorded at its previous start, waits
// for it to exit, and launches a fresh UI window if one was running. Failures
// are logged and never prevent the tray from starting.
func reloadUIOnVersionChange(ctx context.Context, configPath, currentVersion, selfExe string, reloader uiReloader) {
	if abs, err := filepath.Abs(configPath); err == nil {
		configPath = abs
	}
	versionFile := filepath.Join(filepath.Dir(configPath), trayVersionFileName)
	prevVersion, err := readTrayVersion(versionFile)
	if err != nil {
		slog.Warn("could not read previous tray version", "path", versionFile, "err", err)
	}
	if err == nil && prevVersion == currentVersion {
		return
	}
	shouldRecord := true
	defer func() {
		if !shouldRecord {
			return
		}
		if werr := writeTrayVersion(versionFile, currentVersion); werr != nil {
			slog.Warn("could not record tray version", "path", versionFile, "err", werr)
		}
	}()

	uiPath, err := reloader.resolveUI(selfExe)
	if err != nil {
		slog.Debug("skipping UI reload: sibling UI binary unavailable", "err", err)
		return
	}
	procs, err := reloader.listProcs()
	if err != nil {
		slog.Warn("could not list processes to reload UI window", "err", err)
		shouldRecord = false
		return
	}

	var matched []uiproc.Process
	for _, p := range procs {
		if uiproc.MatchExecPath(p.ExecPath, uiPath) {
			matched = append(matched, p)
		}
	}
	if len(matched) == 0 {
		return
	}

	var stoppedAny, anyStopErr bool
	for _, p := range matched {
		if err := reloader.stopProc(ctx, p.PID); err != nil {
			slog.Warn("could not stop previous UI window", "pid", p.PID, "err", err)
			anyStopErr = true
			continue
		}
		stoppedAny = true
	}
	if anyStopErr {
		shouldRecord = false
		return
	}
	if !stoppedAny {
		return
	}
	if err := reloader.launchUI(uiPath); err != nil {
		slog.Warn("could not relaunch UI window after update", "path", uiPath, "err", err)
	}
}

func readTrayVersion(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func writeTrayVersion(path, ver string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, trayVersionFileName+".*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := io.WriteString(tmp, ver+"\n"); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// wireRuntimeStatePersistence implements issue #149's "seed
// from disk at startup + save on every successful handshake"
// contract at the cmd wiring layer. Kept here, not inside
// internal/tray, for the same reason SetQueueDeps accepts
// narrow Drainer/Pruner interfaces from cmd/branchdam-agent
// rather than importing *queue.Store directly: the tray
// internal is interface-only, no direct I/O, unit-testable
// with fakes; the cmd layer is the one place where the
// concrete runtime state file path is known.
//
// The four branches correspond to the four runtime state
// conditions on disk:
//
//  1. Path() errored (e.g. LOCALAPPDATA unset on Windows,
//     os.UserHomeDir failed on a daemon). The cross-restart
//     signal is unavailable for this session; we warn and
//     skip both seeding and the save callback so no stale
//     state can be written somewhere we can't predict.
//  2. Load() errored but the file *exists* (Load returns
//     (zero, nil) for missing/empty/corrupt, so a non-nil
//     err means a real I/O failure -- usually a permission
//     revocation on a file the agent used to own). The
//     user had a cross-restart signal and has now lost it.
//     We log at ERROR (this is the loudest non-fatal
//     severity slog offers, reserved for "operator
//     attention required") and skip the save callback so a
//     successful drain doesn't silently overwrite the
//     unreadable file with a fresh stamp -- which would
//     hide the underlying permission problem from the
//     next session's Load.
//  3. Load() returned a non-zero LastHandshakeAt. The
//     happy path: prior session ended with a successful
//     handshake, this session should render it.
//  4. Load() returned a zero LastHandshakeAt (missing,
//     empty, or corrupt file). The "never" sentinel; we
//     wire the save callback so this session establishes
//     the first cross-restart signal.
//
// The runtime state file path, the Load function, and the
// Save function are injected as fields on the
// runtimeStateOps struct so a unit test can exercise all
// four branches (the production wiring passes the real
// runtime package functions; tests pass fakes that return
// the condition under test). This is the same
// dependency-injection shape tray.NewRunner uses for
// Ingester/Drainer/Pruner -- the production code path
// stays a one-liner that calls wireRuntimeStateWithOps
// with the real ops, and the test code can call the same
// function with synthetic ops.
func wireRuntimeStatePersistence(runner *tray.Runner) map[string]time.Time {
	return wireRuntimeStateWithOps(runner, runtimeStateOps{
		Path: runtimeState.Path,
		Load: runtimeState.Load,
		Save: runtimeState.Save,
	})
}

// runtimeStateOps is the testable surface of
// wireRuntimeStatePersistence. The function fields are
// directly the runtime package's exported functions in
// production, and stand-ins in tests -- the indirection is
// the only way to exercise the four branches of the switch
// (Path() can only return one specific kind of error per
// platform; Load() can be made to return synthetic errors
// for tests; Save() likewise).
type runtimeStateOps struct {
	Path func() (string, error)
	Load func(path string) (runtimeState.State, error)
	Save func(path string, st runtimeState.State) error
}

func wireRuntimeStateWithOps(runner *tray.Runner, ops runtimeStateOps) map[string]time.Time {
	runtimePath, pathErr := ops.Path()
	if pathErr != nil {
		slog.Warn("could not resolve runtime state path; cross-restart LastHandshakeAt will not survive this session", "err", pathErr)
		return nil
	}
	rt, loadErr := ops.Load(runtimePath)
	switch {
	case loadErr != nil:
		slog.Error("runtime state load FAILED; cross-restart LastHandshakeAt is unavailable this session and the next save will be skipped to avoid overwriting an unreadable file with a fresh one (investigate filesystem permissions on the runtime state file)", "path", runtimePath, "err", loadErr)
		return nil
	case !rt.LastHandshakeAt.IsZero():
		runner.SeedLastHandshakeAt(rt.LastHandshakeAt)
		slog.Info("seeded LastHandshakeAt from runtime state", "path", runtimePath, "at", rt.LastHandshakeAt)
		runner.SetOnSuccessfulHandshake(handshakeSaveCallback(ops, runtimePath))
		runner.SetOnSuccessfulSync(syncSaveCallback(ops, runtimePath))
	default:
		runner.SetOnSuccessfulHandshake(handshakeSaveCallback(ops, runtimePath))
		runner.SetOnSuccessfulSync(syncSaveCallback(ops, runtimePath))
	}
	return rt.IntegrationLastSyncAt
}

// handshakeSaveCallback returns the callback invoked on every successful
// drain handshake. It preserves Resolve scope and any legacy migration
// fields while serializing the read-modify-write with scope persistence.
// Atomic rename protects file contents; this mutex additionally prevents
// concurrent callbacks from losing one another's fields.
var runtimeStateWriteMu sync.Mutex

func handshakeSaveCallback(ops runtimeStateOps, runtimePath string) func(t time.Time) error {
	return func(t time.Time) error {
		runtimeStateWriteMu.Lock()
		defer runtimeStateWriteMu.Unlock()
		cur, err := ops.Load(runtimePath)
		if err != nil {
			return err
		}
		cur.LastHandshakeAt = t
		return ops.Save(runtimePath, cur)
	}
}

func syncSaveCallback(ops runtimeStateOps, runtimePath string) func(id tray.IntegrationID, t time.Time) error {
	return func(id tray.IntegrationID, t time.Time) error {
		runtimeStateWriteMu.Lock()
		defer runtimeStateWriteMu.Unlock()
		cur, err := ops.Load(runtimePath)
		if err != nil {
			return err
		}
		if cur.IntegrationLastSyncAt == nil {
			cur.IntegrationLastSyncAt = make(map[string]time.Time)
		}
		cur.IntegrationLastSyncAt[string(id)] = t
		return ops.Save(runtimePath, cur)
	}
}

// wireResolveSyncer connects the resolve DB syncer to the runtime state
// file. Called once at startup after buildIntegrationDeps, and again on
// every settings reload (settings.go) so a rebuilt resolveDBSyncer gets the
// same wiring.
func wireResolveSyncer(_ *tray.Runner, syncer *resolveDBSyncer) {
	runtimePath, pathErr := runtimeState.Path()
	if pathErr != nil {
		slog.Warn("could not resolve runtime state path; resolve database scope will not be persisted this session", "err", pathErr)
		return
	}

	// Load the legacy membership set (migration hints for the first
	// snapshot) and the last confirmed database scope.
	runtimeStateWriteMu.Lock()
	rt, err := runtimeState.Load(runtimePath)
	runtimeStateWriteMu.Unlock()
	if err == nil && len(rt.ResolveEmittedMemberships) > 0 {
		entries := make([]tray.SyncMembershipEntry, len(rt.ResolveEmittedMemberships))
		for i, e := range rt.ResolveEmittedMemberships {
			entries[i] = tray.SyncMembershipEntry{MediaPath: e.MediaPath, TimelineID: e.TimelineID}
		}
		syncer.prevMemberships = entries
	}
	if err == nil {
		syncer.previousScopeID = rt.ResolveScopeID
	}

	// A confirmed server snapshot supersedes the legacy local membership
	// baseline.
	syncer.onSaveScope = wireResolveScopeCallback(runtimePath)
}

func wireResolveScopeCallback(runtimePath string) func(scopeID string) error {
	return func(scopeID string) error {
		runtimeStateWriteMu.Lock()
		defer runtimeStateWriteMu.Unlock()
		rt, err := runtimeState.Load(runtimePath)
		if err != nil {
			return err
		}
		rt.ResolveScopeID = scopeID
		rt.ResolveEmittedMemberships = nil
		rt.ResolveMembershipCapReached = false
		return runtimeState.Save(runtimePath, rt)
	}
}

// probeArchive tests whether the archive destination is reachable before an
// online ingest pass is attempted. If uploadStream is true, it calls the
// authenticated branchDAM hello endpoint within a 2-second timeout and
// reports unreachable on no answer or a 5xx (a 4xx refusal is reachable),
// and on a redirect, with ingest.HoldRedirected as the reason. Otherwise it
// verifies that archiveRoot can be stat'd within 2 seconds.
func probeArchive(ctx context.Context, archiveRoot string, client *branchdam.Client, uploadStream bool) (bool, ingest.HoldReason) {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	if uploadStream {
		if client == nil {
			return false, ""
		}
		_, err := client.Hello(probeCtx)
		// A server that answers with a 4xx refusal (a revoked key, 403) is
		// reachable: the ingest goes ahead and each file reports the
		// refusal, rather than every upload of the card being queued as
		// "server unreachable" (ingest.HoldUnreachable) and retried by the
		// drain forever. No answer, or a 5xx, is unreachable.
		var redirect *branchdam.RedirectError
		if errors.As(err, &redirect) {
			return false, ingest.HoldRedirected
		}
		var httpErr *branchdam.HTTPError
		return err == nil || (errors.As(err, &httpErr) && httpErr.StatusCode >= 400 && httpErr.StatusCode < 500), ""
	}

	if archiveRoot == "" {
		return false, ""
	}

	statCh := make(chan error, 1)
	go func() {
		_, err := os.Stat(archiveRoot)
		statCh <- err
	}()

	select {
	case <-probeCtx.Done():
		return false, ""
	case err := <-statCh:
		return err == nil, ""
	}
}
