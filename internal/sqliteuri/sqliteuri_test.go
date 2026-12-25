package sqliteuri

import (
	"net/url"
	"runtime"
	"testing"
)

func TestFileEscapes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("expects a POSIX absolute path")
	}
	got, err := File("/a b/100%?#.db", url.Values{"mode": {"ro"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := "file:///a%20b/100%25%3F%23.db?mode=ro"; got != want {
		t.Errorf("File = %q, want %q", got, want)
	}
}

func TestEscapePath(t *testing.T) {
	got := EscapePath("/O'Brien (x)/100%20?#.db")
	if want := "/O'Brien (x)/100%2520%3F%23.db"; got != want {
		t.Errorf("EscapePath = %q, want %q", got, want)
	}
}
