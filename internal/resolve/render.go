package resolve

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// renderJobQuery reads the finished jobs of Resolve's render queue.
const renderJobQuery = `
SELECT "SyRecordInfo_id", "Timeline", "RecordStartFrame", "RecordEndFrame",
    "RecordTotalFrame", "RecordFPS", "FieldsBlob"
FROM "SyRecordInfo"
WHERE "Status" = 'COMPLETE'
`

// maxRenderEntries is the server's limit on render jobs in one snapshot, and
// on the clip paths of all of them together.
const maxRenderEntries = 10000

// renderJob is one row of renderJobQuery with its parsed fields.
type renderJob struct {
	id, timelineID      string
	startFrame          sql.NullString // inclusive
	endFrame            sql.NullString // inclusive
	totalFrames, fpsRaw sql.NullString
	fields              renderFields
}

// renderJobs reads the finished render jobs. A job whose row or fields cannot
// be read is left out and counted in unreadable.
func (d *DB) renderJobs(ctx context.Context) (jobs []renderJob, unreadable int, err error) {
	var rows *sql.Rows
	if d.conn != nil {
		rows, err = d.conn.QueryContext(ctx, renderJobQuery)
	} else {
		rows, err = d.db.QueryContext(ctx, renderJobQuery)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("resolve: run render job query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, timelineID sql.NullString
		var job renderJob
		var blob []byte
		if err := rows.Scan(&id, &timelineID, &job.startFrame, &job.endFrame,
			&job.totalFrames, &job.fpsRaw, &blob); err != nil {
			unreadable++
			continue
		}
		fields, err := parseFieldsBlob(blob)
		if err != nil {
			unreadable++
			continue
		}
		job.id, job.timelineID, job.fields = id.String, timelineID.String, fields
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("resolve: iterate render job rows: %w", err)
	}
	return jobs, unreadable, nil
}

// serverTakesRenders reports whether the last handshake listed resolveRenders.
func (s *Syncer) serverTakesRenders() bool {
	c, ok := s.SnapshotClient.(capabilityReporter)
	return ok && c.HasCapability(branchdam.CapabilityResolveRenders)
}

// readRenderJobs reads the render jobs when the server takes them. A failure is
// logged and leaves them out: it must not stop the clip snapshot.
func (s *Syncer) readRenderJobs(ctx context.Context) []renderJob {
	if !s.serverTakesRenders() {
		return nil
	}
	jobs, unreadable, err := s.DB.renderJobs(ctx)
	if err != nil {
		s.logger().Warn("resolve-sync: cannot read render jobs; syncing clips only", "err", err)
		return nil
	}
	if unreadable > 0 {
		s.logger().Warn("resolve-sync: skipping render jobs that cannot be parsed", "jobs", unreadable)
	}
	return jobs
}

func parseNumber(s sql.NullString) (float64, bool) {
	if !s.Valid {
		return 0, false
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s.String), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// duration is the job's length in seconds.
func (j renderJob) duration() (float64, bool) {
	total, ok1 := parseNumber(j.totalFrames)
	fps, ok2 := parseNumber(j.fpsRaw)
	if !ok1 || !ok2 || total <= 0 || fps <= 0 {
		return 0, false
	}
	d := total / fps
	return d, d > 0 && !math.IsInf(d, 0)
}

// renderedClipPaths lists the media of the job's timeline that overlaps the
// frames [first, last]. A clip whose position cannot be read is included.
func renderedClipPaths(clips []TimelineClip, timelineID string, first, last float64) []string {
	paths := []string{}
	for _, clip := range clips {
		if clip.TimelineID != timelineID {
			continue
		}
		start, ok1 := parseNumber(clip.StartFrame)
		length, ok2 := parseNumber(clip.Duration)
		if ok1 && ok2 && (start > last || start+length <= first) {
			continue
		}
		paths = append(paths, clip.MediaFilePath)
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// newestPerOutput keeps, of the jobs naming one output file, the one that
// started last. The result is newest first.
func newestPerOutput(jobs []renderJob) []renderJob {
	sorted := slices.Clone(jobs)
	slices.SortFunc(sorted, func(a, b renderJob) int {
		return cmp.Or(cmp.Compare(b.fields.startedUnix, a.fields.startedUnix), cmp.Compare(a.id, b.id))
	})
	seen := make(map[string]bool, len(sorted))
	return slices.DeleteFunc(sorted, func(j renderJob) bool {
		path := filepath.Clean(j.fields.path)
		dup := seen[path]
		seen[path] = true
		return dup
	})
}

// buildRenders turns jobs into the snapshot's renders: those of a timeline in
// the snapshot whose output is a file on this machine. Online-only outputs are
// added to onlineOnly. Only a cancelled pass is an error.
func (s *Syncer) buildRenders(ctx context.Context, jobs []renderJob, clips []TimelineClip,
	timelines map[string]string, onlineOnly map[string]bool) ([]branchdam.ResolveSnapshotRender, error) {
	cache := s.FastHashes
	if cache == nil {
		cache = &FastHashCache{}
	}
	var out []branchdam.ResolveSnapshotRender
	var invalid, unreadable, overLimit, paths int
	seen := make(map[string]bool)
	for _, job := range newestPerOutput(jobs) {
		if _, ok := timelines[job.timelineID]; !ok {
			continue
		}
		// A path of another OS is not one of this machine's files.
		if !filepath.IsAbs(job.fields.path) {
			continue
		}
		// The server refuses the whole snapshot for an invalid render.
		id, idErr := uuid.Parse(job.id)
		duration, hasDuration := job.duration()
		first, hasFirst := parseNumber(job.startFrame)
		last, hasLast := parseNumber(job.endFrame)
		if idErr != nil || seen[id.String()] || !hasDuration || !hasFirst || !hasLast {
			invalid++
			continue
		}
		file, err := cache.fingerprintFile(ctx, filepath.Clean(job.fields.path))
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		if errors.Is(err, errOnlineOnly) {
			onlineOnly[filepath.Clean(job.fields.path)] = true
			continue
		}
		if err != nil {
			unreadable++
			continue
		}
		// An older file is not what this job wrote.
		if file.hash == "" || file.mtime/1e9 < job.fields.startedUnix {
			continue
		}
		media := renderedClipPaths(clips, job.timelineID, first, last)
		if len(out) == maxRenderEntries || paths+len(media) > maxRenderEntries {
			overLimit++
			continue
		}
		paths += len(media)
		seen[id.String()] = true
		out = append(out, branchdam.ResolveSnapshotRender{
			JobID: job.id, TimelineID: job.timelineID, FastHash: file.hash, SizeBytes: file.size,
			RenderedAtUnix: job.fields.startedUnix, DurationSeconds: duration, MediaFilePaths: media,
		})
	}
	if invalid > 0 {
		s.logger().Warn("resolve-sync: skipping render jobs with an unreadable ID, frame range or frame rate", "jobs", invalid)
	}
	if unreadable > 0 {
		s.logger().Warn("resolve-sync: skipping render jobs whose output was not read; they are tried again next pass",
			"jobs", unreadable)
	}
	if overLimit > 0 {
		s.logger().Warn("resolve-sync: leaving out the oldest render jobs over the server's limit", "jobs", overLimit)
	}
	return out, nil
}
