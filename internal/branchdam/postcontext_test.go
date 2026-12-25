package branchdam

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDetachDeadline(t *testing.T) {
	expired, cancelExpired := context.WithTimeout(context.Background(), 0)
	defer cancelExpired()
	ctx, cancel := DetachDeadline(expired, time.Minute)
	defer cancel()
	if err := ctx.Err(); err != nil {
		t.Errorf("after an expired deadline: %v", err)
	}

	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	ctx, cancel = DetachDeadline(cancelled, time.Minute)
	defer cancel()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Errorf("already cancelled: %v", ctx.Err())
	}

	parent, cancelParent := context.WithCancel(context.Background())
	ctx, cancel = DetachDeadline(parent, time.Minute)
	defer cancel()
	cancelParent()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Error("cancelling the parent did not cancel the detached context")
	}
}
