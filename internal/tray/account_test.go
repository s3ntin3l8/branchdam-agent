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

// A drain pass alone raises and clears the notice.
func TestDrainUpdatesAccountNotice(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fd := &fakeDrainer{summary: DrainSummary{AccountDisabled: true}}
	r.SetQueueDeps(nil, fd, nil)

	r.TriggerDrain(context.Background())
	st := r.Status(UpdateStatus{})
	if st.AccountNotice != AccountDisabledMessage || TrayTooltip(st) != AccountDisabledMessage {
		t.Errorf("notice = %q, tooltip = %q", st.AccountNotice, TrayTooltip(st))
	}

	st.Busy, st.BusyCard = true, "CARD"
	if got := TrayTooltip(st); got == AccountDisabledMessage {
		t.Errorf("tooltip = %q while busy, want ingest progress", got)
	}

	fd.summary = DrainSummary{HandshakeOK: true}
	r.TriggerDrain(context.Background())
	st = r.Status(UpdateStatus{})
	if st.AccountNotice != "" || TrayTooltip(st) == AccountDisabledMessage {
		t.Errorf("notice = %q, tooltip = %q, want both cleared", st.AccountNotice, TrayTooltip(st))
	}
}

type identProbe struct {
	errProbe
	identity string
}

func (p *identProbe) ServerIdentity() string { return p.identity }

// A reload that rebuilds the probe for the same server keeps the notice; one
// for another server drops it.
func TestProbeRebuildKeepsAccountNoticeForSameServer(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetServerProbe(&identProbe{identity: "one"})
	r.noteAccountState(true, false)

	r.SetServerProbe(&identProbe{identity: "one"})
	if got := r.Status(UpdateStatus{}).AccountNotice; got != AccountDisabledMessage {
		t.Errorf("notice = %q after a rebuild for the same server", got)
	}
	r.SetServerProbe(&identProbe{identity: "two"})
	if got := r.Status(UpdateStatus{}).AccountNotice; got != "" {
		t.Errorf("notice = %q after a change of server", got)
	}
}

// Replacing the probe drops a notice about the previous server.
func TestProbeSwapClearsAccountNotice(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	r.noteAccountState(true, false)
	r.SetServerProbe(&errProbe{})
	if got := r.Status(UpdateStatus{}).AccountNotice; got != "" {
		t.Errorf("notice = %q after a probe swap", got)
	}
}
