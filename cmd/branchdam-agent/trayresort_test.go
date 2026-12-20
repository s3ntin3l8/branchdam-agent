package main

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

func TestTrayResortPromptMapsExitCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  *fakeDialogRunner
		want tray.ResortAnswer
	}{
		{"ok moves", &fakeDialogRunner{exitCode: dialogExitOK}, tray.ResortMove},
		{"extra shows the plan", &fakeDialogRunner{exitCode: dialogExitExtraButton}, tray.ResortShowPlan},
		{"canceled cancels", &fakeDialogRunner{exitCode: dialogExitCanceled}, tray.ResortCancel},
		{"failed cancels", &fakeDialogRunner{exitCode: dialogExitFailed}, tray.ResortCancel},
		{"error cancels", &fakeDialogRunner{err: errors.New("no display")}, tray.ResortCancel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := trayResortPrompt(tc.run.Run)(context.Background(), "text", true); got != tc.want {
				t.Errorf("answer = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTrayResortPromptExtraButtonOnlyWhenAllowed(t *testing.T) {
	run := &fakeDialogRunner{exitCode: dialogExitOK}
	p := trayResortPrompt(run.Run)
	p(context.Background(), "text", true)
	p(context.Background(), "text", false)
	if !slices.Contains(run.calls[0], "-extra-button") {
		t.Errorf("allowShow=true args lack -extra-button: %v", run.calls[0])
	}
	if slices.Contains(run.calls[1], "-extra-button") {
		t.Errorf("allowShow=false args still have -extra-button: %v", run.calls[1])
	}
}
