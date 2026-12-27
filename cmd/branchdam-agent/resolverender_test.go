package main

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
)

// renderFieldsBlob builds the Qt map of a render job's FieldsBlob.
func renderFieldsBlob(path string, started int64) []byte {
	str := func(b []byte, s string) []byte {
		units := utf16.Encode([]rune(s))
		b = binary.BigEndian.AppendUint32(b, uint32(2*len(units)))
		for _, u := range units {
			b = binary.BigEndian.AppendUint16(b, u)
		}
		return b
	}
	b := binary.BigEndian.AppendUint32(nil, 1) // version
	b = binary.BigEndian.AppendUint32(b, 2)    // entries
	b = str(b, "RenderFilePath")
	b = append(binary.BigEndian.AppendUint32(b, 10), 0)
	b = str(b, path)
	b = str(b, "StartRecordingTime")
	b = append(binary.BigEndian.AppendUint32(b, 4), 0)
	return binary.BigEndian.AppendUint64(b, uint64(started))
}

func addRenderJob(t *testing.T, syncer *resolveDBSyncer, jobID, film string, started int64) {
	t.Helper()
	path := strings.TrimSuffix(strings.TrimPrefix(syncer.databaseURL, "file:"), "?mode=ro")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(context.Background(), `CREATE TABLE "SyRecordInfo" ("SyRecordInfo_id" TEXT,
		"Timeline" TEXT, "Status" TEXT, "RecordStartFrame" INTEGER, "RecordEndFrame" INTEGER,
		"RecordTotalFrame" INTEGER, "RecordFPS" TEXT, "FieldsBlob" BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(context.Background(),
		`INSERT INTO "SyRecordInfo" VALUES (?, 'tl-1', 'COMPLETE', 0, 99, 100, '25', ?)`,
		jobID, renderFieldsBlob(film, started)); err != nil {
		t.Fatal(err)
	}
}

func TestResolveSyncSendsRenders(t *testing.T) {
	const jobID = "7b0f3c2e-5a11-4d8e-9c47-1f2a6b9d0e35"
	server, client := newMatchServer(t, branchdam.CapabilityResolveRenders)
	handshake(t, client)
	clip := localClip(t)
	film := localClip(t)
	info, err := os.Stat(film)
	if err != nil {
		t.Fatal(err)
	}
	wantHash, err := hashing.FastHash(strings.NewReader("original"), info.Size())
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now().Add(-time.Hour).Unix()
	syncer := matchSyncer(t, client, clip)
	addRenderJob(t, syncer, jobID, film, started)

	for _, dryRun := range []bool{false, true} {
		// A dry run is posted only to a server that also matches clips.
		if dryRun {
			server, client = newMatchServer(t, branchdam.CapabilityResolveRenders, branchdam.CapabilityResolveClipMatching)
			handshake(t, client)
			syncer.snapshotClient, syncer.checker, syncer.dryRun = client, client, true
		}
		summary, err := syncer.Sync(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var got branchdam.ResolveSnapshot
		if err := json.Unmarshal([]byte(server.bodies[0]), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Renders) != 1 {
			t.Fatalf("renders = %+v", got.Renders)
		}
		r := got.Renders[0]
		if r.JobID != jobID || r.TimelineID != "tl-1" || r.FastHash != wantHash || r.SizeBytes != info.Size() ||
			r.RenderedAtUnix != started || r.DurationSeconds != 4 || !slices.Equal(r.MediaFilePaths, []string{clip}) {
			t.Fatalf("render = %+v", r)
		}
		if summary.FilmsLinked != 1 {
			t.Fatalf("dryRun %v: summary = %+v", dryRun, summary)
		}
	}
}

func TestResolveSyncWithoutRenderCapabilitySendsNoRenders(t *testing.T) {
	for _, tc := range []struct {
		name         string
		capabilities []string
		handshake    bool
	}{
		{"not listed", []string{branchdam.CapabilityResolveClipMatching}, true},
		{"before a handshake", []string{branchdam.CapabilityResolveRenders}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, client := newMatchServer(t, tc.capabilities...)
			if tc.handshake {
				handshake(t, client)
			}
			syncer := matchSyncer(t, client, localClip(t))
			addRenderJob(t, syncer, "7b0f3c2e-5a11-4d8e-9c47-1f2a6b9d0e35", localClip(t), 1)
			if _, err := syncer.Sync(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(server.bodies) != 1 || strings.Contains(server.bodies[0], "renders") {
				t.Fatalf("bodies = %v", server.bodies)
			}
		})
	}
}
