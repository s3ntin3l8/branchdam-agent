package branchdam

import (
	"fmt"
	"net/http"
)

// RedirectError is returned when the server answers a request with a 3xx.
// No request that carries the device key follows a redirect: Go's client
// keeps custom headers such as X-API-Key across one, and turns a POST into
// a GET on 301/302/303, whose 200 would read as success.
//
// It is not an *HTTPError, and IsTransportError counts it: the server was
// not reached, so queued rows stay pending until server.baseUrl is
// corrected.
type RedirectError struct {
	StatusCode int
	// Scheme and Host are the redirect target's, both empty when the answer
	// named none. The path and query are deliberately not kept.
	Scheme string
	Host   string
}

// Error names the target's scheme and host and what to change.
func (e *RedirectError) Error() string {
	to := ""
	if e.Host != "" {
		to = fmt.Sprintf(" to %s://%s", e.Scheme, e.Host)
	}
	return fmt.Sprintf("branchdam: the server answered with a redirect (HTTP %d)%s, which is not followed -- correct server.baseUrl", e.StatusCode, to)
}

// redirectError is the *RedirectError of a 3xx response, else nil.
func redirectError(resp *http.Response) error {
	if resp.StatusCode < 300 || resp.StatusCode > 399 {
		return nil
	}
	e := &RedirectError{StatusCode: resp.StatusCode}
	// Location resolves a relative header against the request URL.
	if u, err := resp.Location(); err == nil {
		e.Scheme, e.Host = u.Scheme, u.Host
	}
	return e
}

// refusingRedirects is a shallow copy of hc that returns a 3xx as the
// response instead of following it. hc itself is not changed.
func refusingRedirects(hc *http.Client) *http.Client {
	cp := *hc
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cp
}
