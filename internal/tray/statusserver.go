package tray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// statusPageView is what handleStatusJSON renders -- deliberately a
// superset of Status with presentation-only fields (Version), not a second
// source of truth: it always derives from a live Status()/Settings() call.
// Settings is CONFIG state (enabled, dry run, catalog path) that Status
// deliberately never carries -- see Status.Integrations' own doc comment.
//
// This used to also be the browsable HTML status page's view model (a
// hand-maintained Go template at assets/index.html, since removed): it
// duplicated the Wails window's Settings/status rendering in a second
// templating language with no consumer of its own, so it was dropped in
// favor of the window as the single settings/status surface. Every route
// this server exposes now serves this same JSON shape -- see mux.
type statusPageView struct {
	Version  string       `json:"version"`
	Status   Status       `json:"status"`
	Settings SettingsView `json:"settings,omitempty"`
}

// StatusServer is the embedded localhost status page: spec §7.2's three
// things (watch directories, scratch usage, queue status), the last thing
// the M1 gate needs since the queue is a stub until M2. StatusFunc is
// called fresh on every request -- there is no caching layer here, this is
// a single operator's own workstation, not a service under load.
type StatusServer struct {
	// Addr is normalized to a loopback-only address by NewStatusServer --
	// see normalizeLoopback's doc comment for why a bare ":port" is
	// rewritten rather than trusted as-is.
	Addr       string
	StatusFunc func() Status
	// SettingsFunc supplies the CONFIG-state half of the Integrations
	// section (enabled, dry run, catalog path) -- nil-tolerant, since
	// several existing tests construct a StatusServer as a bare struct
	// literal with no settings source; handleStatusJSON renders an empty
	// SettingsView in that case rather than calling a nil func.
	SettingsFunc func() SettingsView
	Version      string

	// Actions, Settings, and Token gate the hardened /api/* surface (see
	// statusapi.go) -- all three are nil-tolerant, matching SettingsFunc's
	// own precedent: a StatusServer built without them (as most existing
	// tests still do, and as any caller not wiring the API in yet) serves
	// the legacy read-only page/status endpoints exactly as before, and
	// registerAPIRoutes's handlers each 503 rather than panic when Actions
	// or Settings is nil.
	Actions  ActionRunner
	Settings Settings
	// Updates gates the one on-demand self-update actuator
	// (POST /api/actions/check-update) -- nil-tolerant like Actions/
	// Settings above, so a StatusServer that doesn't wire it just 503s
	// that one route rather than panicking. A separate field/interface
	// from Actions on purpose: Runner (ActionRunner's implementation) has
	// no self-update knowledge at all, and growing tray.SelfUpdater (the
	// tray menu's own contract for ApplyLatest/Rollback) to add this
	// status-API concern would churn every implementation and fake of
	// that interface for something they don't need.
	Updates UpdateChecker
	// UpdateApply starts the destructive update action asynchronously. It is
	// nil-tolerant like Updates so older/test-only StatusServers still serve
	// the rest of the API unchanged.
	UpdateApply UpdateApplier
	// UpdateRollback starts a rollback to the previous version
	// asynchronously -- UpdateApply's counterpart, equally nil-tolerant.
	UpdateRollback UpdateRollbacker
	// PairConfirm shows the operator confirmation dialog for deep-link
	// pair requests (POST /api/actions/pair with source "deeplink"). Nil
	// refuses such requests (fail closed).
	PairConfirm func(ctx context.Context, title, body string) bool
	// PairNotify reports the outcome of a deep-link pair (nil-tolerant).
	PairNotify func(ctx context.Context, title, message string)
	// Token, when set, is the shared secret every /api/* request must
	// present as "Authorization: Bearer <Token>" -- see
	// internal/sessiontoken.Generate and tokenValid. Left empty, every
	// /api/* request is rejected (fail closed), never "auth disabled".
	Token string

	srv *http.Server

	// boundAddr is the address the listener ACTUALLY holds, recorded by
	// Serve before it builds the handler. It is empty until then.
	//
	// "localhost" is a NAME, not an address: net.Listen resolves it through
	// the host's resolver, so on a machine whose resolver maps it to a
	// routable address the listener lands on a routable interface while the
	// configured string still reads "localhost". Deciding from the
	// configured string alone would apply loopback-only protections to a
	// server that is not on loopback.
	boundAddr string

	// ingestBatch is set while a window-started ingest batch
	// (POST /api/actions/ingest-start) is running, so a second click
	// reports "already running" instead of queuing another batch behind
	// Runner.gate.
	ingestBatch atomic.Bool
}

// NewStatusServer builds a StatusServer bound to addr (or its loopback-only
// rewrite -- see normalizeLoopback). statusFunc and settingsFunc are each
// called once per request.
func NewStatusServer(addr string, statusFunc func() Status, settingsFunc func() SettingsView, version string) *StatusServer {
	return &StatusServer{Addr: normalizeLoopback(addr), StatusFunc: statusFunc, SettingsFunc: settingsFunc, Version: version}
}

// normalizeLoopback rewrites a bare ":port" (which net/http would bind to
// every interface) to "127.0.0.1:port". The status page renders local
// filesystem paths and, once M2 lands, queue depth -- there is no reason
// for it to ever be reachable from off the workstation, and binding wide
// open is exactly the kind of thing a Go security scanner (this repo runs
// CodeQL as a required check) flags for good reason. An already-explicit
// host (including a deliberate "0.0.0.0:port") is left untouched.
func normalizeLoopback(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "127.0.0.1" + addr
	}
	if addr == "" {
		return "127.0.0.1:38080"
	}
	return addr
}

// Listen binds s.Addr and returns the listener without serving anything
// yet. Split out from ListenAndServe/Serve so a caller can treat the bind
// itself as a single-instance guard: call Listen before starting anything
// else, and a bind failure ("address already in use") means another tray
// process already holds this port. This is also what makes a self-update
// relaunch safe -- the successor cannot bind here until this listener is
// closed by Serve's shutdown, so a caller must not spawn the successor
// until Serve has returned.
func (s *StatusServer) Listen() (net.Listener, error) {
	return net.Listen("tcp", s.Addr)
}

// mux builds this server's route table. Split out from Serve so tests can
// exercise routing (root vs. unknown paths, method matching) without
// binding a real listener.
func (s *StatusServer) mux() *http.ServeMux {
	mux := http.NewServeMux()
	// All three routes serve the same JSON status view (see statusPageView's
	// doc comment) -- there is no browsable HTML page any more. "/{$}" is
	// the exact-root pattern (Go 1.22+ ServeMux), replacing the old
	// handleIndex's manual "path != /" 404 guard with routing: any other
	// path 404s automatically instead of matching this handler.
	mux.HandleFunc("/{$}", s.handleStatusJSON)
	mux.HandleFunc("/status", s.handleStatusJSON)
	mux.HandleFunc("/status.json", s.handleStatusJSON)
	s.registerAPIRoutes(mux)
	return mux
}

// handler is the root handler Serve installs: mux() behind a Host-header
// check when the server is CONFIGURED for loopback. port is the port the
// listener actually holds (not parsed from s.Addr, which may say ":0" in
// tests).
//
// A browser enforces same-origin by hostname, not by IP, so without this
// check a page on http://attacker.example:38080 whose DNS record is then
// rebound to 127.0.0.1 is "same-origin" with itself and can read
// /status.json (watch dirs, local paths, queue state) straight off the
// loopback listener. The rebound request still carries the attacker's
// hostname in Host, so rejecting any Host that isn't a loopback name or
// IP on this listener's port closes it. Native clients (the Wails window,
// curl) address the server by 127.0.0.1/localhost and pass unchanged.
//
// The gate keys off the CONFIGURED address -- the operator's intent -- and
// not off the address the listener holds. The /api/* route table is the
// half that has to follow the bind (see registerAPIRoutes); this gate must
// not disappear with it. A configured "localhost:38080" that the host's
// resolver mapped to a routable address is still a loopback-only server as
// far as the operator is concerned, and dropping the gate there would let a
// LAN browser read /status.json where it used to get a 403.
//
// Not applied to an operator-widened bind (tray.statusAddr set to a
// non-loopback host): the operator has deliberately made the read-only
// page reachable by whatever name the machine has on the network, which
// this server cannot enumerate; the mutating /api/* routes are already
// absent there (see registerAPIRoutes).
func (s *StatusServer) handler(port string) http.Handler {
	mux := s.mux()
	if !isLoopbackHost(s.Addr) {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHostHeader(r.Host, port) {
			http.Error(w, "host not allowed", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// loopbackHostHeader reports whether a request's Host header names this
// loopback listener: "localhost", a loopback IP literal, or an empty host
// (a client given a bare ":port" statusAddr), and exactly port. A missing
// port is rejected -- 38080 is never a scheme default, so every legitimate
// client sends it.
func loopbackHostHeader(hostHeader, port string) bool {
	host, p, err := net.SplitHostPort(hostHeader)
	if err != nil || p != port {
		return false
	}
	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// statusServerShutdownTimeout bounds Serve's graceful shutdown once ctx is
// cancelled: in-flight requests get this long to finish before Serve closes
// their connections.
const statusServerShutdownTimeout = 5 * time.Second

// Serve runs the status server on ln and blocks until ctx is cancelled,
// then shuts down gracefully (bounded by statusServerShutdownTimeout). Returns
// nil on a ctx-triggered shutdown, including one that had to close a request
// still in flight at the deadline: a slow handler is not a server failure, and
// must not stop the caller from relaunching.
//
// The timeouts on the http.Server below are set for the STATUS-PAGE shape and
// are deliberately aggressive: every /api/* route today is a short read-only
// JSON request. IdleTimeout in particular is shorter than the client's
// sub-minute keep-alive retry window, so an idle keep-alive connection -- and
// the goroutine and file descriptor behind it -- is released promptly.
//
// A route that ever starts streaming (a server probe, sync results,
// update-status polling) is NOT bounded by that. IdleTimeout bounds the idle
// period BETWEEN requests, not an in-flight response: a handler that streams
// for 5s under a 2s IdleTimeout still delivers its full body. The knob that
// would cut such a route mid-stream is WriteTimeout, which is deliberately
// left unset here -- so a future streaming route would be unbounded, not cut.
// Whoever adds one must set WriteTimeout deliberately; raising IdleTimeout
// instead would only pin idle connections (and the goroutine and file
// descriptor behind them) for longer.
func (s *StatusServer) Serve(ctx context.Context, ln net.Listener) error {
	bound := ln.Addr().String()
	_, port, err := net.SplitHostPort(bound)
	if err != nil {
		return fmt.Errorf("tray: status server listener address %q: %w", ln.Addr(), err)
	}
	// A configured loopback address that the host resolved to a routable
	// one: the /api/* routes are not registered (they are gated on the
	// bind), but the read-only status page still answers. Say so on the
	// host -- otherwise the missing routes look like a build that never had
	// them, and nothing in the log says why.
	if isLoopbackHost(s.Addr) && !isLoopbackBound(bound) {
		log.Printf("tray: statusAddr %s bound to %s; the /api/* routes are disabled", s.Addr, bound)
	}
	// Decide the loopback-only question from the address the listener
	// ACTUALLY holds, not from the configured s.Addr string: "localhost" is
	// resolved by the host, and can land on a routable interface. Set before
	// the handler is built, since handler/mux read it.
	s.boundAddr = bound
	// ReadHeaderTimeout alone bounds only the header phase: an idle
	// keep-alive connection (and the goroutine and file descriptor behind
	// it) stayed pinned indefinitely. There is no reason for a status page
	// to hold a connection open.
	//
	// ReadTimeout bounds reading the REQUEST (headers and body), not the
	// handler's execution: a click handler that takes two minutes
	// (drainPruneClickTimeout) still runs to completion under it, because
	// the timeout covers the read side only. WriteTimeout is the knob that
	// would cap the response, and it is deliberately left unset -- see the
	// note on IdleTimeout above.
	s.srv = &http.Server{
		Handler:           s.handler(port),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.srv.Serve(ln)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), statusServerShutdownTimeout)
		defer cancel()
		if err := s.srv.Shutdown(shutdownCtx); err != nil {
			if !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			log.Printf("tray: status server: closing requests still in flight after %s", statusServerShutdownTimeout)
			return s.srv.Close()
		}
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// ListenAndServe binds s.Addr and serves until ctx is cancelled -- a thin
// wrapper over Listen+Serve for callers (and existing tests) that don't
// need the single-instance guard split out.
func (s *StatusServer) ListenAndServe(ctx context.Context) error {
	ln, err := s.Listen()
	if err != nil {
		return err
	}
	return s.Serve(ctx, ln)
}

func (s *StatusServer) handleStatusJSON(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	view := statusPageView{Version: s.Version}
	// StatusFunc is the one func field on the struct that was not
	// nil-tolerant: every other caller checks before use, and a nil here
	// panicked the request -- taking the tray's whole HTTP handler down
	// with it.
	if s.StatusFunc != nil {
		view.Status = s.StatusFunc()
	}
	if s.SettingsFunc != nil {
		view.Settings = s.SettingsFunc().withoutResolveServer()
	}
	if err := json.NewEncoder(w).Encode(view); err != nil {
		log.Printf("tray: status json error: %v", err)
	}
}

// StatusURL returns the http:// URL this server's Addr resolves to, for
// logging and diagnostics. There is no tray menu item that opens it any
// more -- the Wails window is the only status/settings surface -- but the
// JSON endpoint itself (see Serve) is still live for anyone who wants to
// curl it.
func (s *StatusServer) StatusURL() string {
	return fmt.Sprintf("http://%s/", s.Addr)
}
