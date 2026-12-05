package tray

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// TrayTooltip is the single tooltip the tray icon shows for st, computed
// once per refresh. Not-configured and paused take priority (matching the
// icon choice in run_supported.go's refresh); otherwise it is the live
// ingest/queue text from FormatTooltip, with a note appended when uploads
// are held back: the drain gate on a metered connection, or queued work
// waiting while the last server probe failed.
//
// refresh used to set three tooltips in sequence on every tick and let a
// trailing metered-only block overwrite the result with a static
// "branchDAM agent", so ingest progress, the paused state and the
// not-configured state never actually reached the tooltip.
func TrayTooltip(st Status) string {
	switch {
	case st.ConfigIncomplete:
		return "branchDAM agent \u2014 not configured"
	case st.Paused:
		return "branchDAM agent (ingest paused)"
	}
	tip := FormatTooltip(st)
	switch {
	case st.UploadPausedMetered:
		tip += " \u2014 upload paused (metered connection)"
	case st.ServerProbe != nil && !st.ServerProbe.OK && st.QueueStatus.Counts.AwaitingUpload > 0:
		// Queued uploads (or other queued work) waiting on a server the
		// last probe could not reach: the drain sends them once it can.
		tip += " \u2014 upload paused (server unreachable)"
	}
	return tip
}

// FormatTooltip returns the tooltip text to display on the tray icon
// depending on whether an ingest is currently in flight and what progress
// has been reported.
func FormatTooltip(st Status) string {
	pending := st.QueueStatus.Counts.Pending()
	var offlineSuffix string
	if pending == 1 {
		offlineSuffix = " (1 file queued offline)"
	} else if pending > 1 {
		offlineSuffix = fmt.Sprintf(" (%d files queued offline)", pending)
	}

	if !st.Busy {
		return "branchDAM agent" + offlineSuffix
	}
	if st.IngestProgress == nil {
		if card := volumeName(st.BusyCard); card != "" {
			return fmt.Sprintf("Ingesting %s...%s", card, offlineSuffix)
		}
		return "Ingesting..." + offlineSuffix
	}
	return FormatIngestProgress(st.BusyCard, st.BusySince, st.IngestProgress) + offlineSuffix
}

// FormatIngestProgress formats a live ingest progress readout into:
// "Ingesting <card>: <filename> — <bytesDone> / <totalBytes> (<pct>%, <speed>, ~<eta>)"
func FormatIngestProgress(cardPath string, busySince time.Time, p *ingest.ProgressEvent) string {
	card := volumeName(cardPath)

	fileName := filepath.Base(p.Path)
	if fileName == "" || fileName == "." {
		fileName = p.Path
	}

	bytesDoneStr := formatBytes(p.BytesDone)
	totalBytesStr := formatBytes(p.TotalBytes)

	var pct int
	if p.TotalBytes > 0 {
		pct = int((float64(p.BytesDone) / float64(p.TotalBytes)) * 100)
		if pct > 100 {
			pct = 100
		}
	}

	var speedStr string
	var etaStr string
	var rate float64
	if !busySince.IsZero() {
		elapsed := time.Since(busySince)
		if elapsed > 0 && p.BytesDone > 0 {
			rate = float64(p.BytesDone) / elapsed.Seconds()
		}
	}
	if rate > 0 {
		speedStr = formatSpeed(rate)
		remainingBytes := p.TotalBytes - p.BytesDone
		if remainingBytes > 0 {
			remainingSec := float64(remainingBytes) / rate
			etaStr = formatETA(time.Duration(remainingSec * float64(time.Second)))
		}
	}

	var stats []string
	stats = append(stats, fmt.Sprintf("%d%%", pct))
	if speedStr != "" {
		stats = append(stats, speedStr)
	}
	if etaStr != "" {
		stats = append(stats, etaStr)
	}
	statsJoined := strings.Join(stats, ", ")

	if card != "" {
		return fmt.Sprintf("Ingesting %s: %s \u2014 %s / %s (%s)", card, fileName, bytesDoneStr, totalBytesStr, statsJoined)
	}
	return fmt.Sprintf("Ingesting: %s \u2014 %s / %s (%s)", fileName, bytesDoneStr, totalBytesStr, statsJoined)
}

func formatBytes(b int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
		tb = 1024 * gb
	)
	switch {
	case b >= gb:
		return fmt.Sprintf("%.1f GB", float64(b)/float64(gb))
	case b >= mb:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(mb))
	case b >= kb:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(kb))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func formatSpeed(rate float64) string {
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case rate >= float64(gb):
		return fmt.Sprintf("%.1f GB/s", rate/float64(gb))
	case rate >= float64(mb):
		return fmt.Sprintf("%.0f MB/s", rate/float64(mb))
	case rate >= float64(kb):
		return fmt.Sprintf("%.0f KB/s", rate/float64(kb))
	default:
		return fmt.Sprintf("%.0f B/s", rate)
	}
}

func formatETA(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("~%d hr", int(d.Hours()))
	case d >= time.Minute:
		return fmt.Sprintf("~%d min", int(d.Minutes()))
	default:
		return fmt.Sprintf("~%ds", int(d.Seconds()))
	}
}
