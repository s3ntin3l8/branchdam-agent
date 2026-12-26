package resolve

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/lib/pq"
)

// The login Resolve sets up on a project server. It is publicly documented,
// not a secret of this install.
const (
	defaultServerUser     = "postgres"
	defaultServerPassword = "DaVinci" // pragma: allowlist secret
)

// openPostgres connects to a project server. A URL that leaves the password
// out gets the default login first and, only when the server rejects that,
// one more try as written, where the driver looks up PGPASSWORD and ~/.pgpass.
func openPostgres(ctx context.Context, databaseURL string) (*DB, error) {
	withDefault, ok := defaultLoginURL(databaseURL)
	if !ok {
		return openDSN(ctx, "postgres", databaseURL, databaseURL)
	}
	db, err := openDSN(ctx, "postgres", withDefault, databaseURL)
	if !loginRejected(err) {
		return db, err
	}
	db, err = openDSN(ctx, "postgres", databaseURL, databaseURL)
	if loginRejected(err) {
		return nil, fmt.Errorf("resolve: %s rejected the login; enter a user and password in the settings (integrations.resolvedb.databaseUrl): %w",
			StripCredentials(databaseURL), err)
	}
	return db, err
}

// defaultLoginURL is databaseURL with the default login filled in. It reports
// false for a URL that names a password, another user, or a connection service
// (which may hold either).
func defaultLoginURL(databaseURL string) (string, bool) {
	u, err := url.Parse(databaseURL)
	if err != nil {
		return "", false
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || q.Get("password") != "" || q.Get("service") != "" {
		return "", false
	}
	user := u.User.Username()
	if password, _ := u.User.Password(); password != "" {
		return "", false
	}
	if q.Has("user") {
		user = q.Get("user")
	}
	if user != "" && user != defaultServerUser {
		return "", false
	}
	q.Del("user")
	q.Del("password")
	u.RawQuery = q.Encode()
	u.User = url.UserPassword(defaultServerUser, defaultServerPassword)
	return u.String(), true
}

// loginRejected reports whether the server refused the user or password
// (SQLSTATE 28P01 or 28000), as opposed to any other failure.
func loginRejected(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && (pqErr.Code == "28P01" || pqErr.Code == "28000")
}
