package sessiontoken

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// withXDGStateHome points agentlog.Path (and therefore this package) at a
// temp directory on non-Windows/darwin GOOS -- mirrors the seam
// internal/agentlog's own tests rely on (pathForGOOS's "other" branch).
func withXDGStateHome(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skipf("agentlog.Path on %s doesn't honor XDG_STATE_HOME", runtime.GOOS)
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	return dir
}

func TestGenerateWritesFileBesideAgentLog(t *testing.T) {
	dir := withXDGStateHome(t)

	token, err := Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(token) == 0 {
		t.Fatal("token is empty")
	}

	path := filepath.Join(dir, "branchdam-agent", FileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat token file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("token file mode = %o, want 0600", perm)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != token {
		t.Errorf("file contents = %q, want %q", got, token)
	}
}

func TestGenerateRetightensPreExistingLoosePermissions(t *testing.T) {
	dir := withXDGStateHome(t)

	path := filepath.Join(dir, "branchdam-agent", FileName)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Generate(); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("token file mode = %o, want 0600 (os.WriteFile alone only applies mode on creation)", perm)
	}
}

func TestGenerateIsFreshEveryCall(t *testing.T) {
	withXDGStateHome(t)

	first, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	second, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Error("Generate returned the same token twice in a row")
	}
}

func TestReadReturnsWhatGenerateWrote(t *testing.T) {
	withXDGStateHome(t)

	token, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	got, err := Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got != token {
		t.Errorf("Read() = %q, want %q", got, token)
	}
}

func TestReadFailsWhenNoTokenHasBeenGenerated(t *testing.T) {
	withXDGStateHome(t)

	if _, err := Read(); err == nil {
		t.Error("Read succeeded with no token file present, want an error")
	}
}

func TestAddrRoundTripRemoveAndResolve(t *testing.T) {
	dir := withXDGStateHome(t)
	fallback := func() (string, error) { return "127.0.0.1:1111", nil }

	if got, err := ResolveAddr(fallback); err != nil || got != "127.0.0.1:1111" {
		t.Fatalf("no file: ResolveAddr = %q, %v; want fallback", got, err)
	}
	if err := WriteAddr("127.0.0.1:2222"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "branchdam-agent", AddrFileName))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("addr file mode = %o, want 0600", perm)
	}
	if got, err := ResolveAddr(fallback); err != nil || got != "127.0.0.1:2222" {
		t.Fatalf("ResolveAddr = %q, %v; want the bound address", got, err)
	}
	if err := RemoveAddr(); err != nil {
		t.Fatal(err)
	}
	if err := RemoveAddr(); err != nil {
		t.Fatalf("second RemoveAddr: %v", err)
	}
	if got, _ := ResolveAddr(fallback); got != "127.0.0.1:1111" {
		t.Errorf("after remove ResolveAddr = %q, want fallback", got)
	}
}

func TestGenerateRemovesStaleAddr(t *testing.T) {
	withXDGStateHome(t)
	if err := WriteAddr("127.0.0.1:2222"); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAddr(); !os.IsNotExist(err) {
		t.Errorf("ReadAddr after Generate = %v, want not-exist", err)
	}
}

func TestGenerateSurvivesAddrRemovalFailure(t *testing.T) {
	withXDGStateHome(t)
	p, err := addrPath()
	if err != nil {
		t.Fatal(err)
	}
	// A non-empty directory at the path makes os.Remove fail.
	if err := os.MkdirAll(filepath.Join(p, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	tok, err := Generate()
	if err != nil || tok == "" {
		t.Fatalf("Generate = %q, %v; want a token despite the removal failure", tok, err)
	}
}

func TestIsLoopbackAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:38080": true, "[::1]:1": true, "localhost:5": true,
		"0.0.0.0:38080": false, "192.0.2.1:1": false, "127.0.0.1": false, ":80": false, "": false,
	} {
		if got := IsLoopbackAddr(addr); got != want {
			t.Errorf("IsLoopbackAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}
