package tray

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

type probeFunc func(ctx context.Context) (string, error)

func (f probeFunc) Probe(ctx context.Context) (string, error) { return f(ctx) }

var errUnreachable = fmt.Errorf("dial tcp: %w", syscall.ECONNREFUSED)

var shortDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}

func startupRunner(probe probeFunc) *Runner {
	r := &Runner{}
	r.SetServerProbe(probe)
	return r
}

func TestStartupServerProbeHidesFailureBeforeSuccess(t *testing.T) {
	var r *Runner
	calls := 0
	r = startupRunner(func(context.Context) (string, error) {
		calls++
		if got := r.Status(UpdateStatus{}).ServerProbe; got != nil {
			t.Errorf("attempt %d: ServerProbe = %+v, want nil", calls, got)
		}
		if calls == 1 {
			return "", errUnreachable
		}
		return "1.0.0", nil
	})

	r.RunStartupServerProbe(context.Background(), shortDelays)

	if got := r.Status(UpdateStatus{}).ServerProbe; got == nil || !got.OK || calls != 2 {
		t.Errorf("ServerProbe = %+v after %d attempts, want OK after 2", got, calls)
	}
}

func TestStartupServerProbeStoresLastFailure(t *testing.T) {
	var r *Runner
	calls := 0
	r = startupRunner(func(context.Context) (string, error) {
		calls++
		if got := r.Status(UpdateStatus{}).ServerProbe; got != nil {
			t.Errorf("attempt %d: ServerProbe = %+v, want nil", calls, got)
		}
		return "", errUnreachable
	})

	r.RunStartupServerProbe(context.Background(), shortDelays)

	got := r.Status(UpdateStatus{}).ServerProbe
	if got == nil || got.OK || !errors.Is(got.Err, syscall.ECONNREFUSED) {
		t.Errorf("ServerProbe = %+v, want the transport failure", got)
	}
	if calls != 5 {
		t.Errorf("attempts = %d, want 5", calls)
	}
}

func TestStartupServerProbeDoesNotRetryAnAnswer(t *testing.T) {
	redirect := &branchdam.RedirectError{}
	for name, err := range map[string]error{
		"401":             &branchdam.HTTPError{StatusCode: 401},
		"redirect":        redirect,
		"mapped redirect": ErrProbeRedirected,
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			r := startupRunner(func(context.Context) (string, error) {
				calls++
				return "", err
			})

			r.RunStartupServerProbe(context.Background(), shortDelays)

			if got := r.Status(UpdateStatus{}).ServerProbe; got == nil || got.OK || calls != 1 {
				t.Errorf("ServerProbe = %+v after %d attempts, want a failure after 1", got, calls)
			}
		})
	}
}

func TestStartupServerProbeKeepsAnotherProbesSuccess(t *testing.T) {
	type manual struct{}
	var startupCalls atomic.Int32
	failed := make(chan struct{}, 1)
	r := startupRunner(func(ctx context.Context) (string, error) {
		if ctx.Value(manual{}) != nil {
			return "1.0.0", nil
		}
		if startupCalls.Add(1) == 1 {
			failed <- struct{}{}
		}
		return "", errUnreachable
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.RunStartupServerProbe(context.Background(), []time.Duration{500 * time.Millisecond, time.Millisecond})
	}()
	<-failed
	// ran=false only until the first attempt releases probeMu.
	ctx := context.WithValue(context.Background(), manual{}, true)
	for {
		if _, ran := r.TriggerServerProbe(ctx); ran {
			break
		}
		time.Sleep(time.Millisecond)
	}
	<-done

	if got := r.Status(UpdateStatus{}).ServerProbe; got == nil || !got.OK {
		t.Errorf("ServerProbe = %+v, want the success to stay", got)
	}
	if n := startupCalls.Load(); n != 1 {
		t.Errorf("startup attempts = %d, want 1", n)
	}
}

func TestStartupServerProbeStopsOnCancel(t *testing.T) {
	failed := make(chan struct{}, 1)
	r := startupRunner(func(context.Context) (string, error) {
		failed <- struct{}{}
		return "", errUnreachable
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.RunStartupServerProbe(ctx, []time.Duration{time.Hour})
	}()
	<-failed
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunStartupServerProbe did not end after cancel")
	}
	if got := r.Status(UpdateStatus{}).ServerProbe; got != nil {
		t.Errorf("ServerProbe = %+v, want nil", got)
	}
}

func TestStartupServerProbeWithoutProbe(t *testing.T) {
	r := &Runner{}
	r.RunStartupServerProbe(context.Background(), []time.Duration{time.Hour})
	if got := r.Status(UpdateStatus{}).ServerProbe; got != nil {
		t.Errorf("ServerProbe = %+v, want nil", got)
	}
}
