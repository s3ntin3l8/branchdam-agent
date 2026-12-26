package tray

import (
	"context"
	"testing"
)

// A failed handshake keeps the last successful pass's failed-event count; a
// later successful one reporting zero clears it.
func TestStatusFailedEventsCountCarryForward(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fd := &fakeDrainer{}
	r.SetQueueDeps(nil, fd, nil)

	for i, step := range []struct {
		summary DrainSummary
		want    int64
	}{
		{DrainSummary{HandshakeOK: true, FailedEventsCount: 4}, 4},
		{DrainSummary{}, 4},
		{DrainSummary{}, 4},
		{DrainSummary{HandshakeOK: true}, 0},
		{DrainSummary{}, 0},
	} {
		fd.summary = step.summary
		r.TriggerDrain(context.Background())
		if got := r.Status(UpdateStatus{}).FailedEventsCount; got != step.want {
			t.Fatalf("pass %d: FailedEventsCount = %d, want %d", i, got, step.want)
		}
	}
}
