package xmpsync

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// A released sidecar is one the agent removed to free space ("release local
// copies"). A complete snapshot without it would make the server drop its
// values, so what it said is recorded first and keeps being sent. One file
// per sidecar, so a release run beside the tray's sync cannot lose records.

// releasedDir holds the records, beside the state file.
const releasedDir = "xmp-released"

type released struct {
	Key    string `json:"key"`
	Rel    string `json:"rel"`
	Node   string `json:"node"`
	Mtime  int64  `json:"mtime"`
	Values Values `json:"values"`
}

// Ledger is what releasing local copies needs from the sync state.
type Ledger struct {
	StatePath string
	Key       string // CatalogKey of the device and root
	Server    string // the server's base URL
}

// Sent reports whether the sidecar at rel (slash-separated, relative to the
// root), with this size and mtime, was accepted by the server, and for which
// node. A sidecar with nothing the sync sends never counts.
func (l Ledger) Sent(rel string, size int64, mtime time.Time) (node string, ok bool) {
	st := loadState(l.StatePath, l.Key)
	e, had := st.Entries[rel]
	if !had || st.Server != l.Server || !e.Sent || e.Node == "" || e.Values == (Values{}) ||
		e.Size != size || e.Mtime != mtime.UnixNano() {
		return "", false
	}
	return e.Node, true
}

// Keep records what the sidecar at rel says, before the agent removes it.
// One without values or a node is recorded too, so that an edit root emptied
// by releases still reads as expected. A sidecar the sync never saw needs no
// record.
func (l Ledger) Keep(rel string) error {
	e, ok := loadState(l.StatePath, l.Key).Entries[rel]
	if !ok {
		return nil
	}
	data, err := json.Marshal(released{Key: l.Key, Rel: rel, Node: e.Node, Mtime: e.Mtime, Values: e.Values})
	if err != nil {
		return err
	}
	path := recordPath(l.StatePath, l.Key, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeAtomic(path, data)
}

func recordPath(statePath, key, rel string) string {
	sum := sha256.Sum256([]byte(key + "\x00" + rel))
	return filepath.Join(filepath.Dir(statePath), releasedDir, hex.EncodeToString(sum[:])+".json")
}

// retireReleased removes the record of a sidecar that is back and has been
// changed since: its own values count again, also once it is gone. One with
// the recorded mtime may be a release still in progress, and stays.
func retireReleased(statePath string, present []sidecar, records map[string]released) {
	for _, sc := range present {
		r, ok := records[sc.rel]
		if !ok || r.Mtime == sc.mtime {
			continue
		}
		if err := os.Remove(recordPath(statePath, r.Key, r.Rel)); err != nil {
			slog.Warn("xmp-sync: cannot remove a released-sidecar record", "rel", r.Rel, "err", err)
		}
	}
}

// loadReleased returns the records for key by rel.
func loadReleased(statePath, key string) map[string]released {
	out := map[string]released{}
	if statePath == "" {
		return out
	}
	paths, err := filepath.Glob(filepath.Join(globEscape(filepath.Dir(statePath)), releasedDir, "*.json"))
	if err != nil {
		slog.Warn("xmp-sync: cannot list the released sidecars", "err", err)
		return out
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		var r released
		if err == nil {
			err = json.Unmarshal(data, &r)
		}
		if err != nil {
			slog.Warn("xmp-sync: cannot read a released-sidecar record", "path", p, "err", err)
			continue
		}
		if r.Key == key {
			out[r.Rel] = r
		}
	}
	return out
}

// addReleased adds the values of released sidecars to the snapshot. A
// sidecar that is there for the same node wins.
func addReleased(byNode map[string]found, present []sidecar, records map[string]released) {
	for _, sc := range present {
		delete(records, sc.rel)
	}
	live := map[string]bool{}
	for node := range byNode {
		live[node] = true
	}
	for _, r := range records {
		if r.Node == "" || r.Values == (Values{}) {
			continue // nothing to send
		}
		if prev, ok := byNode[r.Node]; live[r.Node] || (ok && prev.mtime >= r.Mtime) {
			continue
		}
		byNode[r.Node] = found{item: item(r.Node, entry{Mtime: r.Mtime, Values: r.Values}), mtime: r.Mtime}
	}
}

func allReleased(entries map[string]entry, records map[string]released) bool {
	for rel, e := range entries {
		if _, ok := records[rel]; !ok && e.Values != (Values{}) {
			return false
		}
	}
	return len(records) > 0
}

func markSent(entries map[string]entry, rels []string) {
	for _, rel := range rels {
		if e, ok := entries[rel]; ok {
			e.Sent = true
			entries[rel] = e
		}
	}
}

// globEscape makes dir literal in a filepath.Glob pattern. Windows has no
// escape character, so "[" is written as a one-character class.
func globEscape(dir string) string {
	out := make([]byte, 0, len(dir))
	for i := 0; i < len(dir); i++ {
		switch dir[i] {
		case '*', '?', '[':
			out = append(out, '[', dir[i], ']')
		default:
			out = append(out, dir[i])
		}
	}
	return string(out)
}
