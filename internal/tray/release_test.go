package tray

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/release"
)

func (a *spyActions) PlanRelease(_ context.Context, paths []string) (string, *release.Report, error) {
	a.releasePaths = paths
	return "1", &release.Report{Bytes: 7}, nil
}

func (a *spyActions) ApplyRelease(_ context.Context, id string) (*release.Report, error) {
	a.releaseID = id
	return &release.Report{}, nil
}

type fakeReleaser struct {
	applied int
	onApply func(ctx context.Context)
}

func (f *fakeReleaser) Plan(context.Context, []string) (*release.Report, error) {
	return &release.Report{}, nil
}

func (f *fakeReleaser) Apply(ctx context.Context, p *release.Report) (*release.Report, error) {
	f.applied++
	if f.onApply != nil {
		f.onApply(ctx)
	}
	return p, ctx.Err()
}

func TestRunnerReleaseAppliesAPlanOnceUnderTheGate(t *testing.T) {
	r := &Runner{}
	rs := &fakeReleaser{}
	r.SetReleaser(rs)
	ctx := context.Background()
	id, _, err := r.PlanRelease(ctx, []string{"/e"})
	if err != nil {
		t.Fatal(err)
	}

	unlock, ok := r.TryLockIdle()
	if !ok {
		t.Fatal("gate held")
	}
	if _, err := r.ApplyRelease(ctx, id); !errors.Is(err, ErrGateBusy) {
		t.Errorf("err = %v, want ErrGateBusy", err)
	}
	unlock()

	r.SetPaused(true)
	if _, err := r.ApplyRelease(ctx, id); !errors.Is(err, ErrPaused) {
		t.Errorf("err = %v, want ErrPaused", err)
	}
	r.SetPaused(false)

	rs.onApply = func(c context.Context) {
		if !r.GateHeld() {
			t.Error("gate not held")
		}
		if !r.CancelIngest() || c.Err() == nil {
			t.Error("cancel did not stop the release")
		}
	}
	if _, err := r.ApplyRelease(ctx, id); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if _, err := r.ApplyRelease(ctx, id); !errors.Is(err, errReleaseStale) || rs.applied != 1 {
		t.Errorf("err = %v, applied %d", err, rs.applied)
	}
	if r.GateHeld() {
		t.Error("gate still held")
	}
}

func TestReleaseRoutes(t *testing.T) {
	spy := &spyActions{}
	h := (&StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: spy}).handler("38080")
	post := func(path, body string) *httptest.ResponseRecorder {
		req := newAuthedRequest(http.MethodPost, path, []byte(body))
		req.Host = "127.0.0.1:38080"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, bad := range []string{`{}`, `{"paths":["rel"]}`} {
		if rec := post("/api/actions/release-plan", bad); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code %d", bad, rec.Code)
		}
	}
	body, err := json.Marshal(map[string][]string{"paths": {filepath.Join(t.TempDir(), "a")}})
	if err != nil {
		t.Fatal(err)
	}
	rec := post("/api/actions/release-plan", string(body))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"planId":"1"`) || !strings.Contains(rec.Body.String(), `"bytes":7`) {
		t.Errorf("plan: %d %s", rec.Code, rec.Body)
	}
	if rec := post("/api/actions/release-apply", `{}`); rec.Code != http.StatusBadRequest {
		t.Errorf("apply without id: %d", rec.Code)
	}
	if rec := post("/api/actions/release-apply", `{"planId":"1"}`); rec.Code != http.StatusOK || spy.releaseID != "1" {
		t.Errorf("apply: %d %q", rec.Code, spy.releaseID)
	}
}
