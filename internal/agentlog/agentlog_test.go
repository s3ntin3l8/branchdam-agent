package agentlog

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSanitize(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "LF", in: "before\nafter", want: `before\nafter`},
		{name: "CR", in: "before\rafter", want: `before\rafter`},
		{name: "CRLF", in: "before\r\nafter", want: `before\r\nafter`},
		{name: "multiple line breaks", in: "a\n\rb\r\nc", want: `a\n\rb\r\nc`},
		{name: "benign text", in: "a normal path/file.jpg", want: "a normal path/file.jpg"},
		{name: "empty", in: "", want: ""},
		{name: "unicode", in: "K\u00f6ln \U0001F4F7", want: "K\u00f6ln \U0001F4F7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Sanitize(tt.in); got != tt.want {
				t.Errorf("Sanitize(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func setTestLogRoot(t *testing.T, root string) string {
	t.Helper()
	switch runtime.GOOS {
	case "windows":
		t.Setenv("LOCALAPPDATA", root)
	case "darwin":
		t.Setenv("HOME", root)
	default:
		t.Setenv("XDG_STATE_HOME", root)
	}
	path, err := Path()
	if err != nil {
		t.Fatalf("Path: %v", err)
	}
	return path
}

func TestPathForGOOSWindows(t *testing.T) {
	t.Setenv("LOCALAPPDATA", `C:\Users\alice\AppData\Local`)
	got, err := pathForGOOS("windows")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(`C:\Users\alice\AppData\Local`, "branchDAM", "logs", "agent.log")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestPathForGOOSWindowsMissingEnv(t *testing.T) {
	t.Setenv("LOCALAPPDATA", "")
	if _, err := pathForGOOS("windows"); err == nil {
		t.Error("expected an error when LOCALAPPDATA is unset")
	}
}

func TestPathForGOOSDarwin(t *testing.T) {
	t.Setenv("HOME", "/Users/alice")
	got, err := pathForGOOS("darwin")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join("/Users/alice", "Library", "Logs", "branchDAM", "agent.log")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestPathForGOOSLinuxWithXDGStateHome(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/home/alice/.state")
	got, err := pathForGOOS("linux")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join("/home/alice/.state", "branchdam-agent", "agent.log")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestPathForGOOSLinuxFallsBackToHome(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "/home/alice")
	got, err := pathForGOOS("linux")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join("/home/alice", ".local", "state", "branchdam-agent", "agent.log")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestSetupWritesToFileAndStderrAndCreatesDir confirms Setup creates the
// parent directory, writes to the file it names, and installs itself as
// slog's process-wide default -- restored afterward so this test can't
// leak its handler into any other test in the package (or, more
// importantly, any other package's tests running in the same binary).
func TestSetupWritesToFileAndStderrAndCreatesDir(t *testing.T) {
	dir := t.TempDir()
	wantPath := setTestLogRoot(t, filepath.Join(dir, "state-root"))

	origDefault := slog.Default()
	defer slog.SetDefault(origDefault)

	path, closeFn, err := Setup()
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer func() { _ = closeFn() }()

	if path != wantPath {
		t.Errorf("got path %q, want %q", path, wantPath)
	}

	slog.Info("hello from test", "k", "v")

	if err := closeFn(); err != nil {
		t.Fatalf("closeFn: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	if !strings.Contains(string(data), "hello from test") {
		t.Errorf("log file missing expected message, got: %s", data)
	}
}

func TestSetupFallsBackToStderrOnPathError(t *testing.T) {
	origDefault := slog.Default()
	defer slog.SetDefault(origDefault)

	// Put the platform's log root at a regular file so MkdirAll must fail.
	dir := t.TempDir()
	unwritable := filepath.Join(dir, "no-such-parent")
	if err := os.WriteFile(unwritable, []byte("occupied by a file, not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = setTestLogRoot(t, unwritable)

	path, closeFn, err := Setup()
	if err == nil {
		t.Fatal("expected an error when the log directory can't be created")
	}
	defer func() { _ = closeFn() }()
	if path == "" {
		t.Error("expected Setup to still report the path it tried to use")
	}

	// Default logger must still work (stderr fallback), not panic or be nil.
	slog.Info("still logging somewhere")
}

func TestRotateIfLargeRenamesOversizedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.log")
	big := make([]byte, maxSizeBytes+1)
	if err := os.WriteFile(path, big, 0o644); err != nil {
		t.Fatal(err)
	}

	rotateIfLarge(path)

	if _, err := os.Stat(path + ".1"); err != nil {
		t.Errorf("expected rotated file %s.1 to exist: %v", path, err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("expected original path to be gone after rotation")
	}
}

func TestRotateIfLargeLeavesSmallFileAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.log")
	if err := os.WriteFile(path, []byte("small"), 0o644); err != nil {
		t.Fatal(err)
	}

	rotateIfLarge(path)

	if _, err := os.Stat(path + ".1"); err == nil {
		t.Error("did not expect rotation for a small file")
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected original path to still exist: %v", err)
	}
}

func TestSlogBridgePrintAndPrintf(t *testing.T) {
	dir := t.TempDir()
	_ = setTestLogRoot(t, dir)

	origDefault := slog.Default()
	defer slog.SetDefault(origDefault)

	path, closeFn, err := Setup()
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer func() { _ = closeFn() }()

	bridge := SlogBridge{}
	bridge.Print("plain message", 1, 2)
	bridge.Printf("formatted %s %d", "message", 42)

	if err := closeFn(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "plain message") {
		t.Errorf("Print's message missing from log, got: %s", data)
	}
	if !strings.Contains(string(data), "formatted message 42") {
		t.Errorf("Printf's message missing from log, got: %s", data)
	}
}

// TestSetupLogFileModeIsOwnerOnly pins the S-1 fix from issue #95: the
// agent log file carries no secret today, but X-API-Key and other
// sensitive strings flow through it in INFO-level traces -- a 0o644 log
// file would re-leak anything logged into world-readable territory.
// OpenFile must request 0o600; the resolved file mode after Setup
// closes the loop.
func TestSetupLogFileModeIsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits don't apply on Windows; agentlog uses ACLs there")
	}
	dir := t.TempDir()
	_ = setTestLogRoot(t, dir)

	origDefault := slog.Default()
	defer slog.SetDefault(origDefault)

	path, closeFn, err := Setup()
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("closeFn: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat log file: %v", err)
	}
	want := os.FileMode(0o600)
	got := info.Mode().Perm()
	if got != want {
		t.Errorf("log file mode = %#o, want %#o (owner-only)", got, want)
	}
}

// TestAgentLogChmodsExistingFileOnOpen pins the S-1 follow-on from review
// feedback on #95: the 0o600 mode OpenFile requests only applies when
// O_CREATE actually creates the file. An existing agent.log written by a
// pre-#95 build (or any other world-readable log) would otherwise stay at
// its old mode on append -- re-leaking any secret logged into it. Setup
// must chmod the file to 0o600 after OpenFile succeeds.
func TestAgentLogChmodsExistingFileOnOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits don't apply on Windows; agentlog uses ACLs there")
	}
	dir := t.TempDir()
	path := setTestLogRoot(t, filepath.Join(dir, "state-root"))

	// Pre-create an agent.log in the world-readable mode a pre-#95 build
	// would have left behind, simulating an upgrade-in-place scenario.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("previously written by an older build\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origDefault := slog.Default()
	defer slog.SetDefault(origDefault)

	_, closeFn, err := Setup()
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("closeFn: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat log file: %v", err)
	}
	if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
		t.Errorf("after Setup, log file mode = %#o, want %#o (existing 0o644 file should be tightened)", got, want)
	}
}

// TestRotateIfLargeChmodsRotatedFile pins the S-1 follow-on for the
// rotation path: an oversized agent.log that gets renamed to agent.log.1
// would otherwise carry its old (pre-#95, world-readable) mode into the
// rotated copy -- and the .1 sibling is the more likely container for
// any X-API-Key logged shortly before rotation, since it holds recent
// activity. rotateIfLarge must chmod the .1 file to 0o600 after the
// rename succeeds.
func TestRotateIfLargeChmodsRotatedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits don't apply on Windows; agentlog uses ACLs there")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.log")
	big := make([]byte, maxSizeBytes+1)
	if err := os.WriteFile(path, big, 0o644); err != nil {
		t.Fatal(err)
	}

	rotateIfLarge(path)

	info, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatalf("stat rotated log file: %v", err)
	}
	if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
		t.Errorf("rotated log file mode = %#o, want %#o (renamed .1 should be tightened to 0o600)", got, want)
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

// TestLogWriterWritesFileWhenStderrFails mirrors a -H windowsgui binary on
// Windows, where os.Stderr has no valid handle and returns an error. Unlike
// io.MultiWriter(os.Stderr, f), the durable log file must still receive the
// record.
func TestLogWriterWritesFileWhenStderrFails(t *testing.T) {
	var fileBuf bytes.Buffer
	w := logWriter{
		file:   &fileBuf,
		stderr: failingWriter{err: errors.New("handle is invalid")},
	}
	msg := []byte("level=INFO msg=\"tray started\"\n")
	n, err := w.Write(msg)
	if err != nil {
		t.Fatalf("Write err = %v, want nil when file write succeeds", err)
	}
	if n != len(msg) {
		t.Fatalf("Write n = %d, want %d", n, len(msg))
	}
	if fileBuf.String() != string(msg) {
		t.Errorf("file got %q, want %q", fileBuf.String(), string(msg))
	}
}
