package branchdam

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const redirectTestKey = "0123456789abcdef0123456789abcdef" // pragma: allowlist secret

// redirectCalls is every kind of request that carries the device key.
var redirectCalls = map[string]func(context.Context, *Client) error{
	"handshake": func(ctx context.Context, c *Client) error {
		_, err := c.Handshake(ctx, HandshakeRequest{AgentID: "agent-1"})
		return err
	},
	"post event": func(ctx context.Context, c *Client) error {
		_, err := c.PostNodeCreated(ctx, "agent-1", NodeCreatedPayload{})
		return err
	},
	"upload": func(ctx context.Context, c *Client) error {
		_, err := c.Upload(ctx, strings.NewReader("bytes"), UploadOptions{Filename: "a.jpg", SizeBytes: 5})
		return err
	},
	"tus create": func(ctx context.Context, c *Client) error {
		_, err := c.TusCreate(ctx, 5, UploadOptions{Filename: "a.jpg"})
		return err
	},
	"tus offset": func(ctx context.Context, c *Client) error {
		_, err := c.TusOffset(ctx, c.baseURL+tusPath+"/abc")
		return err
	},
	"tus delete": func(ctx context.Context, c *Client) error {
		return c.TusDelete(ctx, c.baseURL+tusPath+"/abc")
	},
	"tus patch": func(ctx context.Context, c *Client) error {
		_, err := c.TusPatch(ctx, c.baseURL+tusPath+"/abc", strings.NewReader("bytes"), 0, 5, UploadOptions{})
		return err
	},
}

// redirectingServer answers every request under /api with status and a
// Location under /moved: on a second server (cross-host) or on itself
// (same-host). A request that reaches /moved counts as followed, and is
// answered 200 with a JSON body.
func redirectingServer(t *testing.T, status int, crossHost bool) (base, wantTarget string, followed *atomic.Int64) {
	t.Helper()
	followed = &atomic.Int64{}
	arrived := func(w http.ResponseWriter) {
		followed.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { arrived(w) }))
	t.Cleanup(target.Close)
	targetBase := strings.Replace(target.URL, "127.0.0.1", "localhost", 1)

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/moved") {
			arrived(w)
			return
		}
		to := "/moved/secret-path?token=secret-query"
		if crossHost {
			to = targetBase + to
		}
		w.Header().Set("Location", to)
		w.WriteHeader(status)
	}))
	t.Cleanup(origin.Close)
	if crossHost {
		return origin.URL, targetBase, followed
	}
	return origin.URL, origin.URL, followed
}

func TestRedirectsAreRefused(t *testing.T) {
	clients := map[string]func() []Option{
		"default clients": func() []Option { return nil },
		"caller clients": func() []Option {
			return []Option{
				WithHTTPClient(&http.Client{Timeout: 5 * time.Second}),
				WithUploadHTTPClient(&http.Client{}),
			}
		},
	}
	for clientName, opts := range clients {
		for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
			for _, crossHost := range []bool{true, false} {
				for callName, call := range redirectCalls {
					name := clientName + "/" + callName + "/" + http.StatusText(status)
					if crossHost {
						name += "/cross-host"
					} else {
						name += "/same-host"
					}
					t.Run(name, func(t *testing.T) {
						base, wantTarget, followed := redirectingServer(t, status, crossHost)
						err := call(context.Background(), New(base, redirectTestKey, opts()...))

						if n := followed.Load(); n != 0 {
							t.Errorf("redirect target received %d requests, want 0", n)
						}
						var re *RedirectError
						if !errors.As(err, &re) {
							t.Fatalf("err = %v, want *RedirectError", err)
						}
						msg := err.Error()
						if !strings.Contains(msg, wantTarget) || !strings.Contains(msg, "server.baseUrl") {
							t.Errorf("error = %q, want the target %s and server.baseUrl", msg, wantTarget)
						}
						for _, leak := range []string{"secret-path", "secret-query", redirectTestKey} {
							if strings.Contains(msg, leak) {
								t.Errorf("error = %q, must not contain %q", msg, leak)
							}
						}
						// Held and retried, never a permanent refusal.
						if !IsTransportError(err) {
							t.Errorf("IsTransportError(%v) = false, want true", err)
						}
					})
				}
			}
		}
	}
}

func TestRedirectPolicyLeavesTheCallersClientAlone(t *testing.T) {
	hc, up := &http.Client{}, &http.Client{}
	New("http://localhost:8080", redirectTestKey, WithHTTPClient(hc), WithUploadHTTPClient(up))
	if hc.CheckRedirect != nil || up.CheckRedirect != nil {
		t.Error("New changed the caller's http.Client")
	}
}
