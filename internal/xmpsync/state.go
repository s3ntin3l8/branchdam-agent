package xmpsync

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
)

// state is what survives between passes and restarts.
type state struct {
	// Key is the catalog key the rest belongs to.
	Key string `json:"key"`
	// Server is the base URL the entries' nodes were looked up on.
	Server string `json:"server,omitempty"`
	// Posted is the digest of the last snapshot the server accepted.
	Posted string `json:"posted,omitempty"`
	// Clean says whether the server took every item of Posted. Nil for a
	// state written before it was recorded: that snapshot is sent again.
	Clean *bool `json:"clean,omitempty"`
	// Entries is keyed on the sidecar's path relative to the root.
	Entries map[string]entry `json:"entries,omitempty"`
}

// entry remembers one sidecar: what it said, and the node it was tied to.
// The node is what keeps a value alive after prune removed the media file
// (and, later, queue.db's row) while the sidecar stayed.
type entry struct {
	Size       int64  `json:"size"`
	Mtime      int64  `json:"mtime"`
	Values     Values `json:"values"`
	Node       string `json:"node,omitempty"`
	Media      string `json:"media,omitempty"` // the file name Node was found by
	MediaSize  int64  `json:"mediaSize,omitempty"`
	MediaMtime int64  `json:"mediaMtime,omitempty"`
	// Recheck asks for Node to be looked up again although the media file
	// is unchanged.
	Recheck bool `json:"recheck,omitempty"`
	// Sent is set once the server has accepted what this version of the
	// sidecar says. Release removes a sidecar on the strength of it.
	Sent bool `json:"sent,omitempty"`
}

// remembers reports whether Node was found for media as it is now.
func (e entry) remembers(media string, info fs.FileInfo) bool {
	return e.Node != "" && e.Media == filepath.Base(media) &&
		e.MediaSize == info.Size() && e.MediaMtime == info.ModTime().UnixNano()
}

// loadState returns the state at path for key. A missing, unreadable or
// foreign file is an empty state: everything is read and sent again.
func loadState(path, key string) state {
	empty := state{Key: key, Entries: map[string]entry{}}
	if path == "" {
		return empty
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("xmp-sync: cannot read the sync state; starting over", "err", err)
		}
		return empty
	}
	var st state
	if err := json.Unmarshal(data, &st); err != nil {
		slog.Warn("xmp-sync: cannot parse the sync state; starting over", "err", err)
		return empty
	}
	if st.Key != key {
		return empty
	}
	if st.Entries == nil {
		st.Entries = map[string]entry{}
	}
	return st
}

// saveState writes st atomically (0600).
func saveState(path string, st state) error {
	if path == "" {
		return nil
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeAtomic(path, data)
}

// writeAtomic replaces path (0600) through a temp file in its directory.
func writeAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }() // no-op once renamed
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
