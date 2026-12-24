package luminar

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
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

// cropTool is the tool name a cropped or straightened photo is reported with.
const cropTool = "Crop"

// editKind says what the current history state did to a photo.
type editKind int

const (
	// editUnknown: the history file is missing, too large, unreadable or of
	// a shape this parser does not know.
	editUnknown editKind = iota
	// editNone: no adjustment and no crop (a no-op or a plain rotation).
	editNone
	editCropOnly
	editAdjusted
)

// readEdit classifies the history state guid and returns its distinct
// tool_name values in order of first appearance, plus "Crop" for a non-zero
// crop_canvas, capped at 50 names of 64 characters. The file is History/<guid>
// in the folder holding the catalog file. It never fails: whatever cannot be
// read is editUnknown, with an empty (non-nil) list.
func readEdit(catalogPath, guid string) (editKind, []string) {
	tools := []string{}
	if guid == "" || guid != filepath.Base(guid) || guid == "." || guid == ".." || strings.ContainsAny(guid, `/\`) {
		return editUnknown, tools
	}
	f, err := os.Open(filepath.Join(filepath.Dir(catalogPath), "History", guid))
	if err != nil {
		return editUnknown, tools
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxHistoryFileBytes+1))
	if err != nil || len(data) > maxHistoryFileBytes {
		return editUnknown, tools
	}
	var h struct {
		Layers json.RawMessage `json:"layers_array"`
		Crop   json.RawMessage `json:"crop_canvas"`
	}
	if err := json.Unmarshal(data, &h); err != nil {
		return editUnknown, tools
	}
	names, adjusted, layersKnown := readLayers(h.Layers)
	cropped, cropKnown := readCrop(h.Crop)

	limit := maxEditTools
	if cropped {
		limit-- // keep room for cropTool
	}
	seen := map[string]bool{cropTool: cropped}
	for _, n := range names {
		if len(tools) == limit {
			break
		}
		if name := cleanToolName(n); name != "" && !seen[name] {
			seen[name] = true
			tools = append(tools, name)
		}
	}
	if cropped {
		tools = append(tools, cropTool)
	}
	switch {
	case adjusted:
		return editAdjusted, tools
	case cropped:
		return editCropOnly, tools
	case layersKnown && cropKnown:
		return editNone, tools
	}
	return editUnknown, tools
}

// jsonList reads a list as Luminar writes it: an array, or "" when empty.
func jsonList(raw json.RawMessage) ([]json.RawMessage, bool) {
	if string(raw) == `""` {
		return nil, true
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil || list == nil {
		return nil, false
	}
	return list, true
}

// readLayers reads layers_array[].edits_array. adjusted is true when any
// edits_array has an entry; known is false when any part has an unknown shape.
func readLayers(raw json.RawMessage) (names []string, adjusted, known bool) {
	layers, known := jsonList(raw)
	for _, rawLayer := range layers {
		var layer struct {
			Edits json.RawMessage `json:"edits_array"`
		}
		if err := json.Unmarshal(rawLayer, &layer); err != nil {
			known = false
			continue
		}
		edits, ok := jsonList(layer.Edits)
		known = known && ok
		for _, rawEdit := range edits {
			adjusted = true
			var e struct {
				ToolName string `json:"tool_name"`
			}
			if json.Unmarshal(rawEdit, &e) == nil {
				names = append(names, e.ToolName)
			}
		}
	}
	return names, adjusted, known
}

// readCrop reads crop_canvas, whose values Luminar writes as strings. Any
// non-zero number in it is a crop. Without one, the canvas is known to be
// zero only if it has crop_rect's x, y, w and h and every value in it reads
// as zero.
func readCrop(raw json.RawMessage) (cropped, known bool) {
	var canvas map[string]any
	if err := json.Unmarshal(raw, &canvas); err != nil {
		return false, false
	}
	cropped, known = readCropValue(canvas)
	rect, _ := canvas["crop_rect"].(map[string]any)
	for _, k := range []string{"x", "y", "w", "h"} {
		if _, ok := rect[k]; !ok {
			known = false
		}
	}
	return cropped, known
}

func readCropValue(v any) (nonZero, known bool) {
	switch v := v.(type) {
	case float64:
		return v != 0, true
	case string:
		if v == "" || v == "false" {
			return false, true
		}
		n, err := strconv.ParseFloat(v, 64)
		return err == nil && n != 0, err == nil
	case bool:
		return false, !v
	case map[string]any:
		known = true
		for _, child := range v {
			n, k := readCropValue(child)
			nonZero, known = nonZero || n, known && k
		}
		return nonZero, known
	}
	return false, false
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
