package config

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// patchMu serialises every Patch in this process. Patch is a
// read-modify-write of the whole file: two unserialised calls (two
// settings saves arriving together from the window and the tray menu)
// would both read the old file and the second rename would silently drop
// the first call's change. Another process editing the file at the same
// moment is not covered -- nothing but an operator's own editor ever does.
var patchMu sync.Mutex

// syncDirFn fsyncs a directory after the rename that replaced the config
// file in it. A package var so tests can observe or fail it.
var syncDirFn = syncDir

// Patch applies dotted-key updates (e.g. "tray.startOnLogin", "server.baseUrl")
// to the YAML file at path and writes it back. Unlike a yaml.Marshal(cfg)
// round-trip, it edits the raw, un-expanded document tree in place: every
// comment survives, and every ${VAR} placeholder this call does not
// explicitly overwrite stays a literal placeholder rather than being baked
// in as its expanded (and, for server.apiKey, secret) value -- see Load's
// expandEnv, which only ever runs on a copy read into memory, never on what
// Patch writes back to disk. A list is replaced as a whole, but an item
// that only repeats an existing one keeps that item's placeholders
// (keepRawItems).
//
// Each change value must be a type yaml.Node.Encode accepts directly: bool,
// string, int, or []string are all a tray settings menu needs today. A key
// path that doesn't exist yet is created (as a block-style YAML mapping);
// a key path that exists has its comments preserved by transplanting them
// from the old value node onto the new one, since a mapping entry's
// association between a HeadComment and its *key* node (not the value
// node) already survives untouched -- Patch never touches key nodes for an
// existing entry, only swaps the value.
//
// A missing file is created (with its parent directory) from an empty
// document, so callers never need to bootstrap config.yaml first.
//
// Calls are serialised process-wide (patchMu), so concurrent Patches each
// see the previous one's result. A path that is a symlink (an operator
// keeping config.yaml in a dotfiles repo, say) is resolved first: the
// link's target is the file read and replaced, and the link itself is
// left alone.
//
// The file is written atomically (temp file in the same directory, mode
// 0600, fsync, then rename, then an fsync of the directory) so a crash
// mid-write can never leave config.yaml truncated or half-written, and a
// power loss right after Patch returns cannot roll the change back. Mode 0600 matters here specifically because
// setting server.apiKey from a dialog writes that secret to disk in
// plaintext -- callers offering that must say so.
//
// Known cosmetic limitation: blank lines between top-level sections are not
// part of yaml.v3's Node/comment model, so a Patch call collapses them.
// This is a formatting-only side effect, verified (patch_test.go) to never
// touch comment text, comment count, or any untouched value -- accepted
// rather than chased, since the alternative (a bespoke line-oriented
// splicer that still has to create nested keys correctly) is meaningfully
// riskier for a purely cosmetic gap.
func Patch(path string, changes map[string]any) error {
	patchMu.Lock()
	defer patchMu.Unlock()
	return patchLocked(path, changes, nil)
}

// patchLocked is Patch's body; the caller holds patchMu. SetRotatedAPIKey
// (rotate.go) calls it under the same lock, so a rotated API key arriving
// on a background handshake and a Settings save cannot drop one another's
// change. A non-nil check runs on the document root as read for this
// patch, before any change: an error from it aborts the patch, so a
// condition decided from the file holds for the bytes that get rewritten.
func patchLocked(path string, changes map[string]any, check func(root *yaml.Node) error) error {
	path, err := resolveSymlinks(path)
	if err != nil {
		return fmt.Errorf("config: patch: %w", err)
	}

	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		// A missing file is patched from an empty document: Load applies
		// defaultConfig() under whatever keys are present, so the result
		// is defaultConfig()-equivalent plus the requested changes (the
		// same shape the tray's starter config has -- unset required
		// fields are advisory-incomplete, not Validate failures). The
		// parent directory is created because neither Load nor
		// DefaultPath ever does. A fresh machine's first caller may be a
		// deep-link `pair`, before any tray/init run.
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("config: patch: create config directory %s: %w", filepath.Dir(path), err)
		}
		raw = nil
	} else if err != nil {
		return fmt.Errorf("config: patch: read %s: %w", path, err)
	}

	var doc yaml.Node
	if len(strings.TrimSpace(string(raw))) == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	} else if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("config: patch: parse %s: %w", path, err)
	}
	if len(doc.Content) == 0 {
		doc.Kind = yaml.DocumentNode
		doc.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("config: patch: %s: document root is not a YAML mapping", path)
	}
	if check != nil {
		if err := check(root); err != nil {
			return err
		}
	}

	// Sorted purely for deterministic output across repeated calls with the
	// same change set (golden-test friendliness) -- correctness doesn't
	// depend on order, since each dotted key is looked up by name at every
	// level, not by position.
	keys := make([]string, 0, len(changes))
	for k := range changes {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, dotted := range keys {
		if err := setPath(root, strings.Split(dotted, "."), changes[dotted]); err != nil {
			return fmt.Errorf("config: patch: set %q: %w", dotted, err)
		}
	}

	out, err := marshalNode(&doc)
	if err != nil {
		return fmt.Errorf("config: patch: encode %s: %w", path, err)
	}

	if err := writeFileAtomic(path, out, 0o600); err != nil {
		return fmt.Errorf("config: patch: %w", err)
	}
	return nil
}

// setPath walks (creating as needed) the mapping nodes named by segments
// and sets the final segment's value, preserving that leaf's existing
// comments when it already exists.
func setPath(mapping *yaml.Node, segments []string, value any) error {
	key := segments[0]
	idx := findKey(mapping, key)

	if len(segments) == 1 {
		valNode, err := scalarNodeFor(value)
		if err != nil {
			return fmt.Errorf("encode value for %q: %w", key, err)
		}
		if idx >= 0 {
			old := mapping.Content[idx+1]
			valNode.HeadComment = old.HeadComment
			valNode.LineComment = old.LineComment
			valNode.FootComment = old.FootComment
			keepRawItems(old, valNode)
			mapping.Content[idx+1] = valNode
		} else {
			mapping.Content = append(mapping.Content, keyNode(key), valNode)
		}
		return nil
	}

	var child *yaml.Node
	if idx >= 0 {
		child = mapping.Content[idx+1]
		if child.Kind != yaml.MappingNode {
			return fmt.Errorf("%q is a %s, not a mapping", key, nodeKindName(child.Kind))
		}
	} else {
		child = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		mapping.Content = append(mapping.Content, keyNode(key), child)
	}
	return setPath(child, segments[1:], value)
}

func findKey(mapping *yaml.Node, key string) int {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return i
		}
	}
	return -1
}

func keyNode(key string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
}

func scalarNodeFor(value any) (*yaml.Node, error) {
	var n yaml.Node
	if err := n.Encode(value); err != nil {
		return nil, err
	}
	return &n, nil
}

func nodeKindName(k yaml.Kind) string {
	switch k {
	case yaml.ScalarNode:
		return "scalar"
	case yaml.SequenceNode:
		return "sequence"
	case yaml.MappingNode:
		return "mapping"
	case yaml.AliasNode:
		return "alias"
	default:
		return "unknown"
	}
}

// marshalNode re-encodes doc with a 2-space indent, matching
// config.example.yaml's existing style (yaml.Marshal's own default is 4).
func marshalNode(doc *yaml.Node) ([]byte, error) {
	var buf strings.Builder
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		_ = enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return []byte(buf.String()), nil
}

// writeFileAtomic writes data to a temp file in path's directory and
// renames it into place, so a crash mid-write never leaves path
// truncated. The temp file is fsynced before the rename and the directory
// after it (best effort), so a successful return means the new content is
// on disk -- a rotated API key is only used once it is (SetRotatedAPIKey).
// The temp file's Close error is surfaced (not discarded) since
// data can still be buffered and unflushed at Close time -- same
// discipline as internal/appbundle.copyExecutable and
// internal/selfupdate.checkWritable.
func writeFileAtomic(path string, data []byte, mode os.FileMode) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".branchdam-agent-config-*.yaml.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, werr := tmp.Write(data); werr != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", werr)
	}
	if cerr := tmp.Chmod(mode); cerr != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", cerr)
	}
	// Without this, the rename below can reach disk before the data does:
	// a power loss then leaves a zero-length config.yaml.
	if serr := tmp.Sync(); serr != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp file: %w", serr)
	}
	// tmp is writable and holds the whole new file's data, unflushed until
	// Close -- unlike a read-only handle's Close, this one is load-bearing
	// and must not be silently discarded.
	if cerr := tmp.Close(); cerr != nil {
		return fmt.Errorf("close temp file: %w", cerr)
	}

	if rerr := os.Rename(tmpPath, path); rerr != nil {
		return fmt.Errorf("rename temp file into place: %w", rerr)
	}
	// The rename is only durable once the directory entry is. The new
	// file is already in place, so a failure here is logged, not
	// returned -- the change took; only its crash-durability is unproven.
	if derr := syncDirFn(dir); derr != nil {
		slog.Warn("config: fsync of config directory failed; the saved change may not survive a power loss", "dir", dir, "err", derr)
	}
	return nil
}

// maxSymlinkHops bounds resolveSymlinks against a link cycle.
const maxSymlinkHops = 40

// resolveSymlinks follows path through any chain of symlinks to the file
// a write should replace. Unlike filepath.EvalSymlinks it also resolves a
// link whose final target does not exist yet (Patch then creates that
// target), and it only follows the last path element at each hop --
// symlinked parent directories need no resolving, since the rename
// happens inside whatever directory the kernel resolves them to.
func resolveSymlinks(path string) (string, error) {
	for hop := 0; hop < maxSymlinkHops; hop++ {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return path, nil
		}
		if err != nil {
			return "", fmt.Errorf("stat %s: %w", path, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return path, nil
		}
		target, err := os.Readlink(path)
		if err != nil {
			return "", fmt.Errorf("read symlink %s: %w", path, err)
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		path = target
	}
	return "", fmt.Errorf("resolve %s: too many levels of symbolic links", path)
}

// syncDir fsyncs dir so a rename inside it is durable. Go's File.Sync is
// fcntl(F_FULLFSYNC) on macOS and fsync elsewhere; Windows has no
// directory fsync (NTFS commits the entry with the rename), so it is a
// no-op there.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir) //nolint:gosec // dir is the config file's own directory
	if err != nil {
		return err
	}
	serr := d.Sync()
	cerr := d.Close()
	if serr != nil {
		return serr
	}
	return cerr
}
