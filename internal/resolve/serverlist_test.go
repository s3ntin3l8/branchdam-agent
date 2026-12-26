package resolve

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const testServerList = "1-Local Database:/Users/me/Library/Application Support/Blackmagic Design/DaVinci Resolve/Resolve Project Library::::DISK\n" +
	"2:Projects192.0.2.10:192.0.2.10:postgres*:hunter2:Projects:QPSQL\n" // pragma: allowlist secret

func TestParseServerList(t *testing.T) {
	want := []Server{{Host: "192.0.2.10", Database: "Projects"}}
	for name, tc := range map[string]struct {
		data     string
		servers  []Server
		complete bool
	}{
		"both examples":   {testServerList, want, true},
		"CRLF":            {strings.ReplaceAll(testServerList, "\n", "\r\n"), want, true},
		"unknown driver":  {testServerList + "3:Other:192.0.2.11:u:p:db:QMYSQL\n", want, false},
		"truncated line":  {testServerList + "3:Other:192.0.2.11:postg", want, false},
		"colon in fields": {"2:n:h:u:pa:ss:db:QPSQL\n", nil, false},
		"no index":        {"n:h:u:p:db:QPSQL\n", nil, false},
		"empty file":      {"", nil, false},
	} {
		got := ParseServerList([]byte(tc.data))
		if !slices.Equal(got.Servers, tc.servers) || got.Complete != tc.complete || got.Err != nil {
			t.Errorf("%s: got %+v", name, got)
		}
	}
	// The result has nowhere to keep a password.
	var fields []string
	for _, f := range reflect.VisibleFields(reflect.TypeOf(Server{})) {
		fields = append(fields, f.Name)
	}
	if !slices.Equal(fields, []string{"Host", "Database"}) {
		t.Errorf("Server fields = %v", fields)
	}
}

func TestReadServerList(t *testing.T) {
	dir := t.TempDir()
	if got := ReadServerList(filepath.Join(dir, "missing")); got.Complete || got.Err != nil {
		t.Errorf("missing: %+v", got)
	}
	// A directory cannot be read as a file.
	if got := ReadServerList(dir); got.Complete || got.Err == nil {
		t.Errorf("unreadable: %+v", got)
	}
	path := filepath.Join(dir, "dblist.conf")
	if err := os.WriteFile(path, []byte(testServerList), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadServerList(path); !got.Complete || len(got.Servers) != 1 {
		t.Errorf("readable: %+v", got)
	}
}

func TestServerURLSharesScopeWithHandWrittenURL(t *testing.T) {
	for server, written := range map[Server]string{
		{Host: "192.0.2.10", Database: "Projects"}:  "postgres://postgres:DaVinci@192.0.2.10:5432/Projects",      // pragma: allowlist secret
		{Host: "db.example", Database: "My Films"}:  "postgres://u:p@db.example:5432/My%20Films?sslmode=require", // pragma: allowlist secret
		{Host: "2001:db8::1", Database: "Projects"}: "postgres://[2001:db8::1]:5432/Projects",
	} {
		if ScopeID(server.URL()) != ScopeID(written) {
			t.Errorf("ScopeID(%s) differs from ScopeID of the hand-written URL", server.URL())
		}
	}
}
