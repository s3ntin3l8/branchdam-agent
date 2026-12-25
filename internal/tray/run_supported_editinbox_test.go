//go:build windows || darwin

package tray

import (
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/editinbox"
)

func TestEditInboxMenuTitle(t *testing.T) {
	held := editinbox.HeldItem{FileName: "a.jpg", Reason: "no_match"}
	for _, c := range []struct {
		in   editinbox.Status
		want string
	}{
		{editinbox.Status{Held: []editinbox.HeldItem{held}, Message: "m"}, "Edit inbox: a.jpg held (no_match) — open inbox page"},
		{editinbox.Status{Held: []editinbox.HeldItem{held, held}}, "Edit inbox: 2 files held — open inbox page"},
		{editinbox.Status{Message: "m", Waiting: 3}, "m"},
		{editinbox.Status{Waiting: 3}, "Edit inbox: 3 waiting — open inbox page"},
	} {
		if got := editInboxMenuTitle(c.in); got != c.want {
			t.Errorf("editInboxMenuTitle(%+v) = %q, want %q", c.in, got, c.want)
		}
	}
}
