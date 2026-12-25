package tray

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

type errProbe struct{ err error }

func (p *errProbe) Probe(context.Context) (string, error) { return "1.0.0", p.err }

func TestAccountDisabledNotice(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	probe := &errProbe{err: &branchdam.HTTPError{StatusCode: http.StatusForbidden, Body: `{"code":"ACCOUNT_DISABLED"}`}}
	r.SetServerProbe(probe)
	status := func() Status { return r.Status(UpdateStatus{}) }

	res, _ := r.TriggerServerProbe(context.Background())
	if res.Err == nil || res.Err.Error() != AccountDisabledMessage {
		t.Errorf("probe err = %v, want the notice", res.Err)
	}
	st := status()
	if st.AccountNotice != AccountDisabledMessage || TrayTooltip(st) != AccountDisabledMessage {
		t.Errorf("notice = %q, tooltip = %q", st.AccountNotice, TrayTooltip(st))
	}

	// An unreachable server says nothing about the account.
	probe.err = errors.New("dial: refused")
	r.TriggerServerProbe(context.Background())
	if status().AccountNotice == "" {
		t.Error("notice cleared by an unreachable server")
	}

	probe.err = nil
	r.TriggerServerProbe(context.Background())
	if got := status().AccountNotice; got != "" {
		t.Errorf("notice = %q after the server accepted the key", got)
	}
}

// A plain 403 raises no notice.
func TestPlainForbiddenRaisesNoAccountNotice(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetServerProbe(&errProbe{err: &branchdam.HTTPError{StatusCode: http.StatusForbidden}})
	r.TriggerServerProbe(context.Background())
	if got := r.Status(UpdateStatus{}).AccountNotice; got != "" {
		t.Errorf("notice = %q, want none", got)
	}
}
