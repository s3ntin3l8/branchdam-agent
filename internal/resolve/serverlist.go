package resolve

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// serverPort is the port a listed project server is reached on; the list names
// none. A hand-written databaseUrl covers any other.
const serverPort = "5432"

// Server is a PostgreSQL project server library named in Resolve's dblist.conf.
// It deliberately has no login: the file's password never leaves the parser.
type Server struct {
	Host     string
	Database string
}

// URL is the connection URL of the server, without a password: Open tries the
// default login, then the driver's own lookup.
func (s Server) URL() string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.User(defaultServerUser),
		Host:     net.JoinHostPort(s.Host, serverPort),
		Path:     "/" + s.Database,
		RawQuery: "sslmode=disable",
	}
	return u.String()
}

// ServerList is what one read of dblist.conf says.
type ServerList struct {
	Servers []Server
	// Complete reports that the file was read and every line understood, so a
	// server missing from Servers is not listed. A missing, unreadable or
	// empty file leaves it false.
	Complete bool
	// Err holds why an existing file could not be read.
	Err error
}

// ParseServerList reads dblist.conf content. A line is an index, ':' or '-',
// then name:host:user:password:database:driver. Lines of any other shape or
// driver are skipped, and leave the list incomplete.
func ParseServerList(data []byte) ServerList {
	var list ServerList
	understood, skipped := 0, 0
	for _, line := range strings.Split(strings.TrimPrefix(string(data), "\ufeff"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		rest := strings.TrimLeft(line, "0123456789")
		if rest == line || rest == "" || (rest[0] != ':' && rest[0] != '-') {
			skipped++
			continue
		}
		// Exactly six fields: with a ':' inside one there is no telling
		// which field is the password.
		fields := strings.Split(rest[1:], ":")
		if len(fields) != 6 {
			skipped++
			continue
		}
		switch host, database := fields[1], fields[4]; fields[5] {
		case "DISK":
			understood++
		case "QPSQL":
			if host == "" || database == "" || strings.ContainsAny(host, " /\\?#@%[]") {
				skipped++
				continue
			}
			understood++
			list.Servers = append(list.Servers, Server{Host: host, Database: database})
		default:
			skipped++
		}
	}
	// Resolve always lists its local library, so a file with no line at all
	// is one being rewritten rather than a list with every server removed.
	list.Complete = understood > 0 && skipped == 0
	return list
}

// serverListPath is Resolve's dblist.conf for goos, or "" when the directory
// it lives under is unknown. appData is %APPDATA% (Roaming). The macOS path is
// that of Resolve 21.2. The Windows and Linux paths are not verified against a
// real install.
func serverListPath(goos, home, appData string) string {
	switch goos {
	case "windows":
		if appData == "" {
			return ""
		}
		return filepath.Join(appData, "Blackmagic Design", "DaVinci Resolve", "Preferences", "dblist.conf")
	case "darwin":
		if home == "" {
			return ""
		}
		return filepath.Join(home, "Library", "Preferences", "Blackmagic Design", "DaVinci Resolve", "dblist.conf")
	default:
		if home == "" {
			return ""
		}
		return filepath.Join(home, ".local", "share", "DaVinciResolve", "configs", "dblist.conf")
	}
}

// ReadServerList reads the dblist.conf at path. A missing file is not an error.
func ReadServerList(path string) ServerList {
	if path == "" {
		return ServerList{}
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ServerList{}
	case err != nil:
		return ServerList{Err: fmt.Errorf("resolve: read project server list: %w", err)}
	}
	return ParseServerList(data)
}

// ReadDefaultServerList is ReadServerList for this machine.
func ReadDefaultServerList() ServerList {
	home, _ := os.UserHomeDir()
	return ReadServerList(serverListPath(runtime.GOOS, home, os.Getenv("APPDATA")))
}
