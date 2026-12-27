package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// The settings window's Resolve project server form: it reads and writes
// integrations.resolvedb.databaseUrl as separate fields. No error built here
// may quote the URL or the password.

const (
	resolveURLKey      = "integrations.resolvedb.databaseUrl"
	defaultResolvePort = "5432"
)

// storedResolveURL is a databaseUrl the form can show and rewrite, split into
// the values the driver (github.com/lib/pq) would connect with.
type storedResolveURL struct {
	url                                  *url.URL
	query                                url.Values
	host, port, database, user, password string
	implicitPort                         bool
	sslMode                              string
}

// parseStoredResolveURL reports false for a value only the config file can
// express: a file: URL, a ${VAR} placeholder, several hosts, a hostaddr or
// service parameter (they decide where the connection goes, past the host
// field), a setting given two different values, a literal "@" after the
// host, or a URL that does not parse. An empty value parses as no server.
func parseStoredResolveURL(raw string) (storedResolveURL, bool) {
	st := storedResolveURL{url: &url.URL{Scheme: "postgres"}, query: url.Values{}, port: defaultResolvePort}
	if raw == "" {
		return st, true
	}
	if strings.Contains(raw, "${") {
		return st, false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Opaque != "" || u.Fragment != "" {
		return st, false
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || q.Get("hostaddr") != "" || q.Get("service") != "" {
		return st, false
	}
	// An unescaped "/" or "?" in a password moves the rest of it, up to its
	// "@", into the path or query, which the form would show.
	if strings.Contains(u.EscapedPath(), "@") || strings.Contains(u.RawQuery, "@") {
		return st, false
	}
	// The driver does not let a query parameter simply override the URL
	// part: of two values it uses the one that sorts last. Refuse to guess.
	conflict := false
	one := func(values ...string) string {
		out := ""
		for _, v := range values {
			if v != "" && out != "" && v != out {
				conflict = true
			}
			if v != "" {
				out = v
			}
		}
		return out
	}
	password, _ := u.User.Password()
	st = storedResolveURL{
		url:          u,
		query:        q,
		host:         one(u.Hostname(), q.Get("host")),
		port:         one(u.Port(), q.Get("port")),
		database:     one(strings.TrimPrefix(u.Path, "/"), q.Get("dbname"), q.Get("database")),
		user:         one(u.User.Username(), q.Get("user")),
		password:     one(password, q.Get("password")), // pragma: allowlist secret
		implicitPort: u.Port() == "" && q.Get("port") == "",
		sslMode:      q.Get("sslmode"),
	}
	if st.port == "" {
		st.port = defaultResolvePort
	}
	if conflict || strings.Contains(st.host, ",") || strings.Contains(st.port, ",") {
		return storedResolveURL{url: &url.URL{Scheme: "postgres"}, query: url.Values{}, port: defaultResolvePort}, false
	}
	return st, true
}

// validResolveHost accepts a host name, an IP address or a Unix socket
// directory, without a port.
func validResolveHost(host string) bool {
	if strings.HasPrefix(host, "/") {
		return !strings.ContainsAny(host, ",\x00\r\n")
	}
	if strings.Contains(host, ":") {
		addr, _, _ := strings.Cut(host, "%")
		return net.ParseIP(addr) != nil && !strings.ContainsAny(host, "/@?#,[] ")
	}
	return !strings.ContainsAny(host, "/\\@?#,[]{}$% \t\r\n")
}

// buildResolveServerURL turns the form's values into a databaseUrl, keeping
// the stored URL's other query parameters.
func buildResolveServerURL(raw string, in tray.ResolveServerInput) (string, error) {
	st, ok := parseStoredResolveURL(raw)
	if !ok {
		return "", errors.New("the database URL is set in the config file; use \"Remove server\" first")
	}

	host := strings.TrimSpace(in.Host)
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	port := strings.TrimSpace(in.Port)
	if port == "" {
		port = defaultResolvePort
	}
	database := strings.TrimSpace(in.Database)
	user := strings.TrimSpace(in.User)

	switch {
	case host == "":
		return "", errors.New("enter the server's host")
	case !validResolveHost(host):
		return "", errors.New("the host must be a name or an IP address, without a port or a URL")
	case database == "":
		return "", errors.New("enter the database name")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", errors.New("the port must be a number from 1 to 65535")
	}

	password := in.Password // pragma: allowlist secret
	switch {
	case password == "" && st.password != "":
		// A stored password only ever goes where it was entered for.
		if host != st.host || port != st.port || user != st.user {
			return "", errors.New("the host, port or user changed: enter the password again")
		}
		password = st.password // pragma: allowlist secret
	case password != "" && user == "" && password != st.password: // pragma: allowlist secret
		return "", errors.New("enter the user this password belongs to")
	}

	u := *st.url
	q := url.Values{}
	for k, v := range st.query {
		switch k {
		case "host", "port", "user", "password", "dbname", "database", "sslmode":
		default:
			q[k] = v
		}
	}

	// Adding ":5432" to a URL written without a port would change the scope
	// branchDAM knows the database by.
	writePort := port
	if st.implicitPort && raw != "" && host == st.host && port == defaultResolvePort && !strings.Contains(host, ":") {
		writePort = ""
	}
	switch {
	case strings.HasPrefix(host, "/"):
		q.Set("host", host)
		u.Host = ""
		if writePort != "" {
			u.Host = ":" + writePort
		}
	case writePort == "":
		u.Host = host
	default:
		u.Host = net.JoinHostPort(host, writePort)
	}
	u.Path, u.RawPath = "/"+database, ""
	// url.String leaves "@" in a path as it is.
	u.RawPath = strings.ReplaceAll(u.EscapedPath(), "@", "%40")

	switch {
	case password != "":
		u.User = url.UserPassword(user, password)
	case user != "":
		u.User = url.User(user)
	default:
		u.User = nil
	}

	mode := "disable"
	if in.UseTLS {
		mode = "require"
		if st.sslMode == "verify-ca" || st.sslMode == "verify-full" {
			mode = st.sslMode
		}
	}
	q.Set("sslmode", mode)
	u.RawQuery, u.ForceQuery = q.Encode(), false

	out := u.String()
	back, ok := parseStoredResolveURL(out)
	if !ok || back.host != host || back.port != port || back.database != database || back.user != user || back.password != password { // pragma: allowlist secret
		return "", errors.New("these values cannot be written as a database URL")
	}
	return out, nil
}

// SetResolveServer saves the Resolve project server form -- see
// tray.Settings.SetResolveServer.
func (s *configSettings) SetResolveServer(in tray.ResolveServerInput) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	// The file as written, not s.cfg: a ${VAR} placeholder must be seen.
	raw, err := readRawResolveURL(s.path)
	if err != nil {
		return err
	}
	next, err := buildResolveServerURL(raw, in)
	if err != nil {
		return err
	}
	return s.setStringLocked(resolveURLKey, next)
}

// readRawResolveURL is databaseUrl as config.yaml writes it, placeholders
// unexpanded. Only that key is decoded, so a placeholder elsewhere in the
// file cannot fail the read. A missing file holds no URL.
func readRawResolveURL(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read config: %w", err)
	}
	var f struct {
		Integrations struct {
			ResolveDB struct {
				DatabaseURL string `yaml:"databaseUrl"`
			} `yaml:"resolvedb"`
		} `yaml:"integrations"`
	}
	if err := yaml.Unmarshal(data, &f); err != nil {
		return "", errors.New("read config: the file does not parse")
	}
	return f.Integrations.ResolveDB.DatabaseURL, nil
}

// rawResolveURL is the value configSettings keeps for Snapshot. An
// unreadable file gives a placeholder, which the form will not overwrite.
func rawResolveURL(path string) string {
	raw, err := readRawResolveURL(path)
	if err != nil {
		return "${unreadable}"
	}
	return raw
}

// resolveServerView is the form's state. It never carries the password.
func resolveServerView(raw string, cfg config.ResolveDBConfig) *tray.ResolveServerView {
	v := &tray.ResolveServerView{
		DetectServer: cfg.DetectServerOrDefault(),
		IncludeLocal: cfg.IncludeLocalOrDefault(),
	}
	st, ok := parseStoredResolveURL(raw)
	if !ok {
		v.ConfigFileOnly = true
		return v
	}
	v.Host, v.Port, v.Database, v.User = st.host, st.port, st.database, st.user
	v.UseTLS = raw != "" && st.sslMode != "disable"
	v.PasswordStored = st.password != "" // pragma: allowlist secret
	return v
}
