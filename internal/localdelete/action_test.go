package localdelete

import (
	"context"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// The sweep applies the handshake's setting: every deleteAction value, a
// missing one (older server) and an unknown one.
func TestSweepByHandshakeSetting(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		deleteAction, deleteDefault string
		wantScope                   string // "" means nothing is sent
		wantAsk                     bool
	}{
		{name: "ignore", deleteAction: "ignore", deleteDefault: "ignore", wantScope: "here"},
		{name: "trash", deleteAction: "trash", deleteDefault: "trash", wantScope: "everywhere"},
		{name: "ask", deleteAction: "ask", deleteDefault: "ask", wantAsk: true},
		{name: "hide_and_review", deleteAction: "hide_and_review", deleteDefault: "ask", wantScope: "review"},
		{name: "deleteAction wins", deleteAction: "trash", deleteDefault: "ignore", wantScope: "everywhere"},
		{name: "missing, trash", deleteDefault: "trash", wantScope: "everywhere"},
		{name: "missing, ignore", deleteDefault: "ignore", wantScope: "here"},
		{name: "missing, ask", deleteDefault: "ask", wantAsk: true},
		{name: "missing, both", wantScope: ""},
		{name: "missing, impossible default", deleteDefault: "hide_and_review", wantAsk: true},
		{name: "unknown, trash", deleteAction: "shred", deleteDefault: "trash", wantScope: "everywhere"},
		{name: "unknown, ask", deleteAction: "shred", deleteDefault: "ask", wantAsk: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "a.jpg")
			keepRootPopulated(t, f.root)
			f.del(t, "a.jpg")
			p := &fakePoster{}

			res, err := Sweep(context.Background(), p, f.store, "agent", f.root, Action(tc.deleteAction, tc.deleteDefault))
			if err != nil {
				t.Fatal(err)
			}
			if res.Ask != tc.wantAsk {
				t.Errorf("Ask = %v, want %v", res.Ask, tc.wantAsk)
			}
			if tc.wantScope == "" {
				if len(p.sent) != 0 {
					t.Fatalf("sent = %+v, want nothing", p.sent)
				}
				return
			}
			if len(p.sent) != 1 || p.sent[0].Scope != tc.wantScope {
				t.Fatalf("sent = %+v, want one scope=%s", p.sent, tc.wantScope)
			}
		})
	}
}

func TestAnswerReviewSendsReviewForTheListedRows(t *testing.T) {
	f := newFixture(t, "a.jpg", "b.jpg", "c.jpg")
	keepRootPopulated(t, f.root)
	f.del(t, "a.jpg")
	f.del(t, "b.jpg")
	p := &fakePoster{}
	ctx := context.Background()
	if _, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultAsk); err != nil {
		t.Fatal(err)
	}
	shown := pendingIDs(t, f.store)
	f.del(t, "c.jpg") // detected after the list was shown
	if _, err := Detect(ctx, f.store, f.root); err != nil {
		t.Fatal(err)
	}
	n, err := Answer(ctx, p, f.store, "agent", f.root, shown, branchdam.DeleteScopeReview)
	if err != nil || n != 2 {
		t.Fatalf("Answer = %d, %v; want 2", n, err)
	}
	for _, s := range p.sent {
		if s.Scope != "review" || s.NodeUUID == "uuid-c.jpg" {
			t.Fatalf("sent = %+v", p.sent)
		}
	}
}
