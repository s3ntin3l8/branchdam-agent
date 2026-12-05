package branchdam

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"syscall"
	"testing"
)

func TestIsTransportError(t *testing.T) {
	dial := &url.Error{Op: "Post", URL: "https://srv/api/v1/agent/upload", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
	dns := &url.Error{Op: "Post", URL: "https://srv/api/v1/agent/upload", Err: &net.DNSError{Err: "no such host", Name: "srv", IsNotFound: true}}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"dial error", fmt.Errorf("branchdam: upload: %w", dial), true},
		{"dns error", dns, true},
		{"connection reset", fmt.Errorf("read: %w", syscall.ECONNRESET), true},
		{"unexpected eof", fmt.Errorf("branchdam: read upload response: %w", io.ErrUnexpectedEOF), true},
		{"idle watchdog", fmt.Errorf("branchdam: upload: %w", ErrUploadStalled), true},
		{"context deadline", fmt.Errorf("branchdam: upload: %w", context.DeadlineExceeded), true},
		{"502", &HTTPError{StatusCode: 502}, true},
		{"503", &HTTPError{StatusCode: 503, Body: "agent authentication is not configured"}, true},
		{"504", fmt.Errorf("wrapped: %w", &HTTPError{StatusCode: 504}), true},

		{"context canceled", fmt.Errorf("branchdam: upload: %w", context.Canceled), false},
		{"url error wrapping cancel", &url.Error{Op: "Post", URL: "x", Err: context.Canceled}, false},
		{"hash mismatch", fmt.Errorf("%w: sent a, server reports b", ErrUploadHashMismatch), false},
		{"checksum mismatch problem", &HTTPError{StatusCode: 400, Body: `{"code":"CHECKSUM_MISMATCH","status":400}`}, false},
		{"400", &HTTPError{StatusCode: 400}, false},
		{"401", &HTTPError{StatusCode: 401}, false},
		{"403", &HTTPError{StatusCode: 403}, false},
		{"404", &HTTPError{StatusCode: 404}, false},
		{"429", &HTTPError{StatusCode: 429}, false},
		{"500", &HTTPError{StatusCode: 500}, false},
		{"503 with a fatal code", &HTTPError{StatusCode: 503, Body: `{"code":"NODE_NOT_OWNER","status":503}`}, false},
		{"local file errno", fmt.Errorf("open local copy: %w", &fs.PathError{Op: "open", Path: "x", Err: syscall.EACCES}), false},
		{"net op error", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ETIMEDOUT}, true},
		{"plain agent error", errors.New("server stored BLAKE3 x, local copy is y"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTransportError(tc.err); got != tc.want {
				t.Errorf("IsTransportError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
