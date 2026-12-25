package tray

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/editinbox"
)

type fakeInbox editinbox.Status

func (f fakeInbox) Snapshot() editinbox.Status { return editinbox.Status(f) }

func TestRunnerEditInboxWiring(t *testing.T) {
	r := &Runner{}
	if st := r.EditInboxStatus(); st.Enabled {
		t.Errorf("status before wiring = %+v", st)
	}
	if err := r.OpenInboxPage(); err == nil {
		t.Error("OpenInboxPage before wiring succeeded")
	}

	var opened []string
	open := func(u string) error { opened = append(opened, u); return nil }
	r.SetEditInbox(fakeInbox{Enabled: true, Waiting: 2}, "dir", "http://one/inbox", open)
	if st := r.EditInboxStatus(); !st.Enabled || st.Waiting != 2 {
		t.Errorf("status = %+v", st)
	}
	if err := r.OpenInboxPage(); err != nil {
		t.Fatal(err)
	}
	r.SetEditInbox(fakeInbox{}, "dir", "http://two/inbox", open) // a settings reload
	if err := r.OpenInboxPage(); err != nil {
		t.Fatal(err)
	}
	if len(opened) != 2 || opened[0] != "http://one/inbox" || opened[1] != "http://two/inbox" {
		t.Errorf("opened %v", opened)
	}
	r.SetEditInbox(fakeInbox{}, "dir", "", open) // server not configured
	if err := r.OpenInboxPage(); err == nil {
		t.Error("OpenInboxPage without a page succeeded")
	}
}

func TestHandleActionOpenInbox(t *testing.T) {
	for _, c := range []struct {
		actions ActionRunner
		want    int
	}{
		{nil, http.StatusServiceUnavailable},
		{&spyActions{inboxErr: errors.New("no page")}, http.StatusBadRequest},
		{&spyActions{}, http.StatusOK},
	} {
		s := &StatusServer{Actions: c.actions}
		rec := httptest.NewRecorder()
		s.handleActionOpenInbox(rec, httptest.NewRequest(http.MethodPost, "/api/actions/open-inbox", nil))
		if rec.Code != c.want {
			t.Errorf("actions %v: code = %d, want %d", c.actions, rec.Code, c.want)
		}
	}
}
