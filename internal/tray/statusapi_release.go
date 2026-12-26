package tray

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/release"
)

// releaseTimeout bounds one plan or apply: both hash every file.
const releaseTimeout = 2 * time.Hour

type releasePlanRequest struct {
	Paths []string `json:"paths"`
}

type releaseApplyRequest struct {
	PlanID string `json:"planId"`
}

// releaseActionResult answers both release routes. A refusal comes back as
// 200 with err, so the window can show it inline.
type releaseActionResult struct {
	PlanID string          `json:"planId,omitempty"`
	Report *release.Report `json:"report,omitempty"`
	Err    string          `json:"err,omitempty"`
}

func (s *StatusServer) handleActionReleasePlan(w http.ResponseWriter, r *http.Request) {
	if s.Actions == nil {
		http.Error(w, "actions not configured", http.StatusServiceUnavailable)
		return
	}
	var req releasePlanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.Paths) == 0 {
		http.Error(w, "paths is required", http.StatusBadRequest)
		return
	}
	for _, p := range req.Paths {
		if !filepath.IsAbs(p) {
			http.Error(w, "paths must be absolute", http.StatusBadRequest)
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), releaseTimeout)
	defer cancel()
	id, report, err := s.Actions.PlanRelease(ctx, req.Paths)
	s.writeJSON(w, http.StatusOK, releaseActionResult{PlanID: id, Report: report, Err: errString(err)})
}

func (s *StatusServer) handleActionReleaseApply(w http.ResponseWriter, r *http.Request) {
	if s.Actions == nil {
		http.Error(w, "actions not configured", http.StatusServiceUnavailable)
		return
	}
	var req releaseApplyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PlanID == "" {
		http.Error(w, "planId is required", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), releaseTimeout)
	defer cancel()
	report, err := s.Actions.ApplyRelease(ctx, req.PlanID)
	s.writeJSON(w, http.StatusOK, releaseActionResult{Report: report, Err: errString(err)})
}
