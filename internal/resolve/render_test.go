package resolve

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
)

type renderSubmitter struct{ ctxCheckingSubmitter }

func (*renderSubmitter) HasCapability(name string) bool {
	return name == branchdam.CapabilityResolveRenders
}

type testJob struct {
	id, timeline, status string
	first, last, total   any
	fps                  any
	blob                 []byte
}

// job renders frames 0-99 of tl1 to path at 25 fps.
func job(path string, started time.Time) testJob {
	return testJob{id: uuid.NewString(), timeline: "tl1", status: "COMPLETE",
		first: 0, last: 99, total: 100, fps: "25", blob: renderBlob(path, started.Unix())}
}

// renderDB holds timeline tl1 with the given clips and, when jobs is not nil,
// the render table.
func renderDB(t *testing.T, clips []TimelineClip, jobs []testJob) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "resolve.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := raw.ExecContext(context.Background(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE "Sm2Timeline" ("Sm2Timeline_id" TEXT PRIMARY KEY, "Name" TEXT)`)
	exec(`CREATE TABLE "Sm2Sequence" ("Sm2Sequence_id" TEXT PRIMARY KEY, "Sm2Timeline_id" TEXT)`)
	exec(`CREATE TABLE "Sm2TiTrack" ("Sm2TiTrack_id" TEXT PRIMARY KEY, "Type" INTEGER, "Sequence" TEXT)`)
	exec(`CREATE TABLE "Sm2TiItem" ("Sm2TiItem_id" TEXT PRIMARY KEY, "Name" TEXT, "MediaFilePath" TEXT, "In" TEXT, "Start" TEXT, "Duration" TEXT, "Sm2TiTrack_id" TEXT)`)
	exec(`INSERT INTO "Sm2Timeline" VALUES ('tl1', 'Master')`)
	exec(`INSERT INTO "Sm2Sequence" VALUES ('seq1', 'tl1')`)
	exec(`INSERT INTO "Sm2TiTrack" VALUES ('track1', 0, 'seq1')`)
	for i, c := range clips {
		exec(`INSERT INTO "Sm2TiItem" VALUES (?, 'clip', ?, '0', ?, ?, 'track1')`,
			string(rune('a'+i)), c.MediaFilePath, c.StartFrame, c.Duration)
	}
	if jobs != nil {
		exec(`CREATE TABLE "SyRecordInfo" ("SyRecordInfo_id" TEXT, "Timeline" TEXT, "Status" TEXT,
			"RecordStartFrame" INTEGER, "RecordEndFrame" INTEGER, "RecordTotalFrame" INTEGER, "RecordFPS" TEXT, "FieldsBlob" BLOB)`)
		for _, j := range jobs {
			exec(`INSERT INTO "SyRecordInfo" VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				j.id, j.timeline, j.status, j.first, j.last, j.total, j.fps, j.blob)
		}
	}
	db, err := Open(context.Background(), "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func clipAt(path, start, duration string) TimelineClip {
	n := func(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
	return TimelineClip{MediaFilePath: path, StartFrame: n(start), Duration: n(duration)}
}

func syncRenders(t *testing.T, db *DB, cache *FastHashCache) (branchdam.ResolveSnapshot, string) {
	t.Helper()
	var logs bytes.Buffer
	client := &renderSubmitter{}
	s := &Syncer{DB: db, AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db", SnapshotClient: client,
		FastHashes: cache, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	if _, err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(client.calls) != 1 {
		t.Fatalf("posts = %d, want 1", len(client.calls))
	}
	return client.calls[0], logs.String()
}

var oneClip = []TimelineClip{clipAt("/media/a.mov", "0", "100")}

func TestRendersListOnlyClipsInRange(t *testing.T) {
	film := writeClips(t, "film.mp4")[0]
	db := renderDB(t, []TimelineClip{
		clipAt("/media/before.mov", "900", "100"), // ends at 999
		clipAt("/media/first.mov", "950", "51"),   // ends at 1000
		clipAt("/media/inside.mov", "1010", "10"),
		clipAt("/media/last.mov", "1099", "50"),
		clipAt("/media/after.mov", "1100", "10"),
		clipAt("/media/unknown.mov", "", "10"),
		clipAt("/media/inside.mov", "1030", "10"),
	}, []testJob{func() testJob {
		j := job(film, time.Now().Add(-time.Hour))
		j.first, j.last, j.total, j.fps = 1000, 1099, 100, "23.976"
		return j
	}()})
	s, _ := syncRenders(t, db, nil)
	if len(s.Renders) != 1 {
		t.Fatalf("renders = %+v", s.Renders)
	}
	want := []string{"/media/first.mov", "/media/inside.mov", "/media/last.mov", "/media/unknown.mov"}
	if got := s.Renders[0]; !slices.Equal(got.MediaFilePaths, want) || math.Abs(got.DurationSeconds-4.1708) > 0.001 {
		t.Fatalf("render = %+v", got)
	}
}

func TestRendersSkipJobsThatShouldNotBeSent(t *testing.T) {
	files := writeClips(t, "film.mp4", "stale.mp4", "shared.mp4", "replaced.mp4")
	past := time.Now().Add(-time.Hour)
	good := job(files[0], past)
	rendering := job(files[0], past)
	rendering.status = "RENDERING"
	missing := job(filepath.Join(t.TempDir(), "gone.mp4"), past)
	folder := job(t.TempDir(), past)
	stale := job(files[1], time.Now().Add(time.Hour))
	older, newer := job(files[2], past.Add(-time.Hour)), job(files[2], past)
	// The newest job's file is not there yet, so the older one does not count.
	overwritten, pending := job(files[3], past), job(files[3], time.Now().Add(time.Hour))
	elsewhere := job(`Z:relative\film.mp4`, past)
	otherTimeline := job(writeClips(t, "other.mp4")[0], past)
	otherTimeline.timeline = "tl-gone"
	badID := job(writeClips(t, "id.mp4")[0], past)
	badID.id = "not-a-uuid"
	noFPS := job(writeClips(t, "fps.mp4")[0], past)
	noFPS.fps = ""
	noRange := job(writeClips(t, "range.mp4")[0], past)
	noRange.first = nil
	s, _ := syncRenders(t, renderDB(t, oneClip, []testJob{good, rendering, missing, folder, stale, older, newer,
		overwritten, pending, elsewhere, otherTimeline, badID, noFPS, noRange}), nil)
	var ids []string
	for _, r := range s.Renders {
		ids = append(ids, r.JobID)
	}
	slices.Sort(ids)
	want := []string{good.id, newer.id}
	slices.Sort(want)
	if !slices.Equal(ids, want) {
		t.Fatalf("sent %v, want %v", ids, want)
	}
}

func TestRendersSkipFileChangedWhileRead(t *testing.T) {
	film := writeClips(t, "film.mp4")[0]
	grow := true
	cache := &FastHashCache{hash: func(r io.ReaderAt, size int64) (string, error) {
		if grow {
			if err := os.WriteFile(film, []byte("still being written"), 0o600); err != nil {
				return "", err
			}
		}
		return hashing.FastHash(r, size)
	}}
	db := renderDB(t, oneClip, []testJob{job(film, time.Now().Add(-time.Hour))})
	if s, _ := syncRenders(t, db, cache); len(s.Renders) != 0 {
		t.Fatalf("sent a file that changed during the read: %+v", s.Renders)
	}
	grow = false
	cache.BeginPass()
	if s, _ := syncRenders(t, db, cache); len(s.Renders) != 1 || s.Renders[0].SizeBytes != int64(len("still being written")) {
		t.Fatalf("renders = %+v", s.Renders)
	}
}

func TestRenderProblemsStillPostClips(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	garbage := make([]byte, 512)
	for i := range garbage {
		garbage[i] = byte(rand.IntN(256))
	}
	truncated := job("/r/a.mp4", past)
	truncated.blob = truncated.blob[:len(truncated.blob)-3]
	random := job("/r/b.mp4", past)
	random.blob = garbage
	null := job("/r/c.mp4", past)
	null.blob = nil
	for _, tc := range []struct {
		name string
		jobs []testJob
		log  string
	}{
		{"no table", nil, "cannot read render jobs"},
		{"bad blobs", []testJob{truncated, random, null}, "cannot be parsed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, logs := syncRenders(t, renderDB(t, oneClip, tc.jobs), nil)
			if len(s.Memberships) != 1 || len(s.Renders) != 0 {
				t.Fatalf("snapshot = %+v", s)
			}
			if !strings.Contains(logs, tc.log) {
				t.Errorf("log lacks %q:\n%s", tc.log, logs)
			}
		})
	}
}
