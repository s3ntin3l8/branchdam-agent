package luminar

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Server limits on edit.tools (docs/luminar-catalog.md, catalog snapshot).
const (
	maxEditTools      = 50
	maxEditToolLength = 64
	// maxHistoryFileBytes bounds one History/<guid> read; a larger file is
	// treated as unparsable rather than pulled into memory.
	maxHistoryFileBytes = 16 << 20
)

// historyFile is the part of a History/<state guid> JSON file the edit steps
// come from: layers_array[].edits_array[].tool_name.
type historyFile struct {
	Layers []struct {
		Edits []struct {
			ToolName string `json:"tool_name"`
		} `json:"edits_array"`
	} `json:"layers_array"`
}

// EditTools returns the distinct tool_name values of the history state guid,
// in order of first appearance, capped at 50 names of 64 characters. The file
// is History/<guid> in the folder holding the catalog file. A missing or
// unparsable file, or a guid that is not a plain file name, is an edit with an
// empty (non-nil) list, never an error: the edit date alone is still worth
// sending.
func EditTools(catalogPath, guid string) []string {
	tools := []string{}
	if guid == "" || guid != filepath.Base(guid) || guid == "." || guid == ".." || strings.ContainsAny(guid, `/\`) {
		return tools
	}
	f, err := os.Open(filepath.Join(filepath.Dir(catalogPath), "History", guid))
	if err != nil {
		return tools
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxHistoryFileBytes+1))
	if err != nil || len(data) > maxHistoryFileBytes {
		return tools
	}
	var h historyFile
	if err := json.Unmarshal(data, &h); err != nil {
		return tools
	}
	seen := map[string]bool{}
	for _, l := range h.Layers {
		for _, e := range l.Edits {
			name := cleanToolName(e.ToolName)
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			tools = append(tools, name)
			if len(tools) == maxEditTools {
				return tools
			}
		}
	}
	return tools
}

// cleanToolName trims a tool name and cuts it to 64 characters. A name with
// a non-printable character is dropped (the server rejects it, and would then
// refuse the whole item).
func cleanToolName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) {
		return ""
	}
	for _, r := range name {
		if !unicode.IsPrint(r) {
			return ""
		}
	}
	if utf8.RuneCountInString(name) > maxEditToolLength {
		name = string([]rune(name)[:maxEditToolLength])
	}
	return name
}
