package main

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

func TestTrayLocalDeletePromptWithReview(t *testing.T) {
	for _, tc := range []struct {
		out  string
		exit int
		err  error
		want tray.LocalDeleteAnswer
	}{
		{out: "Trash on server\n", exit: dialogExitOK, want: tray.LocalDeleteTrash},
		{out: "Keep on server\n", exit: dialogExitOK, want: tray.LocalDeleteKeep},
		{out: "Hide and review\n", exit: dialogExitOK, want: tray.LocalDeleteReview},
		{out: "", exit: dialogExitOK, want: tray.LocalDeleteLater},
		{exit: dialogExitCanceled, want: tray.LocalDeleteLater},
		{err: errors.New("no display"), want: tray.LocalDeleteLater},
	} {
		var args []string
		prompt := trayLocalDeletePrompt(func(_ context.Context, a ...string) (string, int, error) {
			args = a
			return tc.out, tc.exit, tc.err
		})
		if got := prompt(context.Background(), 2, true); got != tc.want {
			t.Errorf("%q exit %d: answer = %v, want %v", tc.out, tc.exit, got, tc.want)
		}
		if !slices.Contains(args, "Hide and review") {
			t.Errorf("args = %v, want the Hide and review choice", args)
		}
	}
}

// An older server (no deleteAction) keeps the two-answer question and is
// never offered, or sent, "review".
func TestOlderServerNeverOffersOrSendsReview(t *testing.T) {
	var args []string
	prompt := trayLocalDeletePrompt(func(_ context.Context, a ...string) (string, int, error) {
		args = a
		return "", dialogExitCanceled, nil
	})
	prompt(context.Background(), 1, false)
	if slices.Contains(args, "Hide and review") {
		t.Errorf("args = %v, want no Hide and review", args)
	}

	h := &deleteDefaultHolder{}
	h.set("", "ask")
	l := &localDeleteReporter{defaults: h}
	if _, err := l.Answer(context.Background(), []string{"r1"}, tray.LocalDeleteReview); err == nil {
		t.Error("review answer for an older server: want an error")
	}
}
