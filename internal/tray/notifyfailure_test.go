package tray

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

type answerGate struct {
	proceed bool
	err     error
}

func (g answerGate) Confirm(context.Context, string, string) (bool, error) {
	return g.proceed, g.err
}

func TestTriggerIngestFailureNotification(t *testing.T) {
	failed := ingest.FileResult{SourcePath: "/c/bad.jpg", Err: errors.New("read error")}
	good := ingest.FileResult{SourcePath: "/c/good.jpg"}

	tests := []struct {
		name string
		fi   *fakeIngester
		want []string
	}{
		{
			name: "run error",
			fi:   &fakeIngester{err: errors.New("read error")},
			want: []string{"Import of CARD failed -- keep the card"},
		},
		{
			name: "one failed file",
			fi:   &fakeIngester{result: ingest.CardResult{Files: []ingest.FileResult{good, failed}}},
			want: []string{"1 file from CARD was not imported -- keep the card"},
		},
		{
			name: "every file failed",
			fi:   &fakeIngester{result: ingest.CardResult{Files: []ingest.FileResult{failed, failed}}},
			want: []string{"2 files from CARD were not imported -- keep the card"},
		},
		{
			name: "user cancel",
			fi: &fakeIngester{
				result: ingest.CardResult{Files: []ingest.FileResult{failed}},
				err:    ingest.ErrCanceled,
			},
		},
		{
			name: "server full is reported once, by the error notifier",
			fi:   &fakeIngester{err: &ingest.InsufficientServerSpaceError{}},
		},
	}
	for _, tt := range tests {
		for _, detected := range []bool{false, true} {
			name := tt.name + "/manual"
			if detected {
				name = tt.name + "/detected"
			}
			t.Run(name, func(t *testing.T) {
				r := NewRunner(tt.fi, nil, "")
				var notes []string
				r.SetNotifier(func(_, msg string) { notes = append(notes, msg) })
				r.SetErrorNotifier(func(string, string) {})
				r.watchDirs = []string{"/Volumes"}

				if detected {
					r.TriggerDetectedIngest(context.Background(), "/Volumes/CARD")
				} else {
					r.TriggerIngest(context.Background(), "/Volumes/CARD")
				}

				if !slices.Equal(notes, tt.want) {
					t.Errorf("notifications = %q, want %q", notes, tt.want)
				}
			})
		}
	}
}

func TestTriggerIngestOfflineFailureNotification(t *testing.T) {
	fi := &fakeIngester{offlineErr: errors.New("read error")}
	r := NewRunner(fi, nil, "")
	r.SetArchiveProber(func(context.Context, string) (bool, ingest.HoldReason) { return false, "" })
	r.SetQueueDeps(&fakeQueueReader{}, nil, nil)
	r.watchDirs = []string{"/Volumes"}
	var notes []string
	r.SetNotifier(func(_, msg string) { notes = append(notes, msg) })

	r.TriggerIngest(context.Background(), "/Volumes/CARD")

	want := []string{"Import of CARD failed -- keep the card"}
	if !slices.Equal(notes, want) {
		t.Errorf("notifications = %q, want %q", notes, want)
	}
}

func TestTriggerIngestFailureAdvice(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		inPlace bool
		want    string
	}{
		{
			name: "folder on a card",
			path: "/Volumes/CARD/DCIM",
			want: "Import of DCIM failed -- keep the card",
		},
		{
			name: "plain folder",
			path: "/home/me/shoot",
			want: "Import of shoot failed -- run the import again",
		},
		{
			name:    "in place",
			path:    "/home/me/shoot",
			inPlace: true,
			want:    "Import of shoot failed -- run the import again",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRunner(&fakeIngester{err: errors.New("read error")}, nil, "")
			r.watchDirs = []string{"/Volumes"}
			ctx := context.Background()
			if tt.inPlace {
				// In place is upload mode only; NAS mode drops it.
				r.uploadMode = true
				ctx = ingest.WithInPlace(ctx)
			}
			var notes []string
			r.SetNotifier(func(_, msg string) { notes = append(notes, msg) })

			r.TriggerIngest(ctx, tt.path)

			if want := []string{tt.want}; !slices.Equal(notes, want) {
				t.Errorf("notifications = %q, want %q", notes, want)
			}
		})
	}
}

// cancelingIngester cancels the run's context mid-walk, as a shutdown does,
// and reports the file in flight as failed.
type cancelingIngester struct {
	fakeIngester
	cancel context.CancelFunc
}

func (c *cancelingIngester) IngestCard(ctx context.Context, _ string) (ingest.CardResult, error) {
	c.cancel()
	return ingest.CardResult{Files: []ingest.FileResult{{Err: ctx.Err()}}}, ctx.Err()
}

func TestTriggerIngestShutdownDoesNotNotify(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := NewRunner(&cancelingIngester{cancel: cancel}, nil, "")
	var notes []string
	r.SetNotifier(func(_, msg string) { notes = append(notes, msg) })

	r.TriggerDetectedIngest(ctx, "/Volumes/CARD")

	if len(notes) != 0 {
		t.Errorf("notifications = %q, want none", notes)
	}
}

func TestTriggerDetectedIngestPromptNotification(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name string
		ctx  context.Context
		gate answerGate
		want []string
	}{
		{
			name: "prompt ended without an answer",
			ctx:  context.Background(),
			gate: answerGate{err: errors.New("dialog exit -1")},
			want: []string{"CARD was not imported: the import prompt closed without an answer -- use Ingest now"},
		},
		{name: "user skips", ctx: context.Background(), gate: answerGate{}},
		{name: "shutdown", ctx: canceled, gate: answerGate{err: context.Canceled}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fi := &fakeIngester{}
			r := NewRunner(fi, nil, "")
			r.SetIngestGate(tt.gate)
			var notes []string
			r.SetNotifier(func(_, msg string) { notes = append(notes, msg) })

			r.TriggerDetectedIngest(tt.ctx, "/Volumes/CARD")

			if !slices.Equal(notes, tt.want) {
				t.Errorf("notifications = %q, want %q", notes, tt.want)
			}
			if len(fi.calls) != 0 {
				t.Errorf("ingest calls = %v, want none", fi.calls)
			}
		})
	}
}
