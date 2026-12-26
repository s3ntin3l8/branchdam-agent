//go:build windows || darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// PickFiles opens a native picker for a selection of files and returns their
// paths, or none if the operator canceled.
func (a *App) PickFiles(title string) ([]string, error) {
	var ctx context.Context = a.ctx
	if ctx == nil {
		return nil, errors.New("window is not ready yet")
	}
	return runtime.OpenMultipleFilesDialog(ctx, runtime.OpenDialogOptions{Title: title})
}

// ReleasePlan asks what releasing the local copies at paths would do -- POST
// /api/actions/release-plan. The agent hashes every file, hence the long
// client. Returns the raw {"planId", "report", "err"} JSON.
func (a *App) ReleasePlan(paths []string) (string, error) {
	return a.releasePost("/api/actions/release-plan", struct {
		Paths []string `json:"paths"`
	}{Paths: paths})
}

// ReleaseApply releases the files of a plan -- POST
// /api/actions/release-apply. Same JSON shape, with what was released.
func (a *App) ReleaseApply(planID string) (string, error) {
	return a.releasePost("/api/actions/release-apply", struct {
		PlanID string `json:"planId"`
	}{PlanID: planID})
}

func (a *App) releasePost(path string, req any) (string, error) {
	reqBody, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	body, err := a.agentRequestWith(a.longSyncClient, http.MethodPost, path, reqBody)
	if err != nil {
		return "", err
	}
	return string(body), nil
}
