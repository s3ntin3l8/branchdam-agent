package branchdam

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAccountDisabledClassification(t *testing.T) {
	disabled := &HTTPError{StatusCode: http.StatusForbidden, Body: `{"title":"Forbidden","status":403,"code":"ACCOUNT_DISABLED"}`}
	if got := disabled.Classification(); got != ClassificationAccountDisabled {
		t.Errorf("Classification() = %v, want ClassificationAccountDisabled", got)
	}
	if disabled.Retryable() || !errors.Is(disabled, ErrAccountDisabled) || IsTransportError(disabled) {
		t.Error("want non-retryable, matching ErrAccountDisabled, not a transport error")
	}

	// A 403 without the code behaves as before.
	for _, body := range []string{"", "forbidden", `{"status":403,"code":"AUTH_FORBIDDEN"}`} {
		plain := &HTTPError{StatusCode: http.StatusForbidden, Body: body}
		if plain.Classification() != ClassificationTransient || !plain.Retryable() || errors.Is(plain, ErrAccountDisabled) {
			t.Errorf("body %q: want today's transient, retryable 403", body)
		}
	}
}

// A tus HEAD answer has no body, so a disabled account must not read as a
// rejected upload (which would fail the queued row).
func TestTusOffsetHeadForbidden(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hello    string
		disabled bool
	}{
		{"disabled", `{"code":"ACCOUNT_DISABLED"}`, true},
		{"other 403", `{"code":"AUTH_FORBIDDEN"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				if r.Method != http.MethodHead {
					_, _ = w.Write([]byte(tc.hello))
				}
			}))
			defer srv.Close()
			_, err := New(srv.URL, "key").TusOffset(context.Background(), srv.URL+tusPath+"/abc")
			if errors.Is(err, ErrAccountDisabled) != tc.disabled || errors.Is(err, ErrTusUploadRejected) == tc.disabled {
				t.Errorf("err = %v, disabled want %v", err, tc.disabled)
			}
		})
	}
}
