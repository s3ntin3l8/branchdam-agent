package resolve

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServer speaks enough of the PostgreSQL protocol to log a client in with
// a cleartext password.
type fakeServer struct {
	addr string
	mu   sync.Mutex
	// logins holds "user:password" for each attempt.
	logins []string
}

// newFakeServer answers a login with the SQLSTATE verdict returns, "" meaning
// accepted.
func newFakeServer(t *testing.T, verdict func(login string) string) *fakeServer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	s := &fakeServer{addr: l.Addr().String()}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(conn, verdict)
		}
	}()
	return s
}

func (s *fakeServer) attempts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.logins)
}

func (s *fakeServer) serve(conn net.Conn, verdict func(string) string) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	read := func() []byte {
		var n uint32
		if binary.Read(r, binary.BigEndian, &n) != nil || n < 4 || n > 1<<16 {
			return nil
		}
		body := make([]byte, n-4)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil
		}
		return body
	}
	send := func(kind byte, body string) {
		msg := binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(body)+4))
		_, _ = conn.Write(append(msg, body...))
	}
	startup := read()
	if len(startup) < 4 {
		return
	}
	var user string
	params := strings.Split(string(startup[4:]), "\x00")
	for i := 0; i+1 < len(params); i += 2 {
		if params[i] == "user" {
			user = params[i+1]
		}
	}
	send('R', "\x00\x00\x00\x03") // cleartext password
	if _, err := r.ReadByte(); err != nil {
		return
	}
	login := user + ":" + strings.TrimRight(string(read()), "\x00")
	s.mu.Lock()
	s.logins = append(s.logins, login)
	s.mu.Unlock()
	if code := verdict(login); code != "" {
		send('E', "SFATAL\x00C"+code+"\x00Mrefused\x00\x00")
		return
	}
	send('R', "\x00\x00\x00\x00")
	send('Z', "I")
	for {
		kind, err := r.ReadByte()
		if err != nil || kind != 'Q' || read() == nil {
			return
		}
		send('C', "SET\x00")
		send('Z', "I")
	}
}

// pgEnv points the driver's password lookup at a .pgpass of its own.
func pgEnv(t *testing.T, pgpass string) {
	t.Helper()
	for _, name := range []string{"PGPASSWORD", "PGUSER", "PGSERVICE", "PGSSLMODE"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "pgpass")
	if err := os.WriteFile(path, []byte(pgpass), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGPASSFILE", path)
}

func TestOpenDefaultLogin(t *testing.T) {
	const (
		standard = "postgres:DaVinci"     // pragma: allowlist secret
		filed    = "postgres:from-pgpass" // pragma: allowlist secret
	)
	only := func(ok string) func(string) string {
		return func(login string) string {
			if login == ok {
				return ""
			}
			return "28P01"
		}
	}
	always := func(code string) func(string) string { return func(string) string { return code } }
	for name, tc := range map[string]struct {
		userinfo string
		query    string
		verdict  func(string) string
		want     []string
		wantErr  string
	}{
		"default accepted":         {"postgres@", "", only(standard), []string{standard}, ""},
		"no user":                  {"", "", only(standard), []string{standard}, ""},
		"rejected, then pgpass":    {"postgres@", "", only(filed), []string{standard, filed}, ""},
		"28000 also retries":       {"postgres@", "", func(l string) string { return map[string]string{standard: "28000"}[l] }, []string{standard, filed}, ""},
		"both rejected":            {"postgres@", "", always("28P01"), []string{standard, filed}, "enter a user and password in the settings"},
		"server error, no retry":   {"postgres@", "", always("53300"), []string{standard}, "refused"},
		"own password":             {"postgres:mine@", "", always("28P01"), []string{"postgres:mine"}, "refused"},
		"own password in query":    {"", "&user=postgres&password=mine", always("28P01"), []string{"postgres:mine"}, "refused"}, // pragma: allowlist secret
		"another user":             {"editor:mine@", "", always("28P01"), []string{"editor:mine"}, "refused"},
		"another user, no default": {"editor@", "", always(""), []string{"editor:"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			server := newFakeServer(t, tc.verdict)
			pgEnv(t, "*:*:*:postgres:from-pgpass\n") // pragma: allowlist secret
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			db, err := Open(ctx, "postgres://"+tc.userinfo+server.addr+"/Projects?sslmode=disable"+tc.query)
			if db != nil {
				_ = db.Close()
			}
			if tc.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				for _, secret := range []string{"DaVinci", "from-pgpass", "mine"} { // pragma: allowlist secret
					if strings.Contains(err.Error(), secret) {
						t.Errorf("error holds a password: %v", err)
					}
				}
			}
			if got := server.attempts(); !slices.Equal(got, tc.want) {
				t.Errorf("logins = %q, want %q", got, tc.want)
			}
		})
	}
}

// A connection that fails before any login is not a rejected login.
func TestOpenConnectionErrorTriesOnlyTheDefault(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var mu sync.Mutex
	accepted := 0
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			accepted++
			mu.Unlock()
			_ = conn.Close()
		}
	}()
	pgEnv(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := Open(ctx, "postgres://"+l.Addr().String()+"/Projects?sslmode=disable"); err == nil {
		t.Fatal("expected a connection error")
	}
	mu.Lock()
	defer mu.Unlock()
	if accepted != 1 {
		t.Errorf("connections = %d, want 1", accepted)
	}
}
