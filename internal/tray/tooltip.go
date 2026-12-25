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
	tip := activityTooltip(st)
	// First, so a truncated tooltip still shows it; not over live progress.
	if st.UpdateRequired != "" && !st.Busy && !st.ConfigIncomplete {
		return st.UpdateRequired + " \u2014 " + tip
	}
	return tip
}

// activityTooltip is TrayTooltip without the update notice.
func activityTooltip(st Status) string {
	switch {
	case st.ConfigIncomplete:
		return "branchDAM agent \u2014 not configured"
	case st.AccountNotice != "" && !st.Busy:
		return st.AccountNotice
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
		why := "server unreachable"
		if st.ServerProbe.Redirected {
			why = "server redirects, correct server.baseUrl"
		}
		tip += " \u2014 upload paused (" + why + ")"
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
	if st.IngestProgress == nil && st.RunProgress == nil {
		if card := volumeName(st.BusyCard); card != "" {
			return fmt.Sprintf("Ingesting %s...%s", card, offlineSuffix)
		}
		return "Ingesting..." + offlineSuffix
	}
	var ingestRP *ingest.RunProgress
	if st.RunProgress != nil {
		rpCopy := st.RunProgress.RunProgress
		ingestRP = &rpCopy
	}
	return FormatIngestProgress(st.BusyCard, st.IngestProgress, ingestRP) + offlineSuffix
}

// FormatIngestProgress formats a live ingest progress readout. When rp is
// non-nil, overall run progress ("x/y files — done / total (pct%, speed, ~eta)")
// is placed before the current file name so it survives if the OS truncates a
// long tooltip; speed and ETA are derived from rp.BytesWorked and rp.StartedAt.
// When rp is nil, no speed or ETA is shown.
func FormatIngestProgress(cardPath string, p *ingest.ProgressEvent, rp *ingest.RunProgress) string {
	card := volumeName(cardPath)

	var fileName string
	if p != nil {
		fileName = filepath.Base(p.Path)
		if fileName == "" || fileName == "." {
			fileName = p.Path
		}
	}

	var overall string
	if rp != nil {
		bytesDoneStr := formatBytes(rp.BytesDone)
		totalBytesStr := formatBytes(rp.BytesTotal)

		var pct int
		if rp.BytesTotal > 0 {
			pct = int((float64(rp.BytesDone) / float64(rp.BytesTotal)) * 100)
			if pct > 100 {
				pct = 100
			}
			if pct < 0 {
				pct = 0
			}
		} else if rp.FilesTotal > 0 && rp.FilesDone >= rp.FilesTotal {
			pct = 100
		}

		var speedStr, etaStr string
		var rate float64
		if !rp.StartedAt.IsZero() && rp.BytesWorked > 0 {
			elapsed := time.Since(rp.StartedAt)
			if elapsed > 0 {
				rate = float64(rp.BytesWorked) / elapsed.Seconds()
			}
		}
		if rate > 0 {
			speedStr = formatSpeed(rate)
			remainingBytes := rp.BytesTotal - rp.BytesDone
			if remainingBytes > 0 {
				remainingSec := float64(remainingBytes) / rate
				etaStr = formatETA(time.Duration(remainingSec * float64(time.Second)))
			}
		}

		stats := []string{fmt.Sprintf("%d%%", pct)}
		if speedStr != "" {
			stats = append(stats, speedStr)
		}
		if etaStr != "" {
			stats = append(stats, etaStr)
		}
		overall = fmt.Sprintf("%d/%d files \u2014 %s / %s (%s)",
			rp.FilesDone, rp.FilesTotal, bytesDoneStr, totalBytesStr, strings.Join(stats, ", "))
	} else if p != nil {
		var pct int
		if p.TotalBytes > 0 {
			pct = int((float64(p.BytesDone) / float64(p.TotalBytes)) * 100)
			if pct > 100 {
				pct = 100
			}
			if pct < 0 {
				pct = 0
			}
		}
		overall = fmt.Sprintf("%s / %s (%d%%)", formatBytes(p.BytesDone), formatBytes(p.TotalBytes), pct)
	}

	body := overall
	if fileName != "" {
		if body != "" {
			body += " \u2014 " + fileName
		} else {
			body = fileName
		}
	}

	if card != "" {
		return fmt.Sprintf("Ingesting %s: %s", card, body)
	}
	return fmt.Sprintf("Ingesting: %s", body)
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
