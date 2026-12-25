package config

import "gopkg.in/yaml.v3"

// keepRawItems puts back, into the replacement list next, each item of the
// list old (as the file writes it) that next only repeats. Callers build a
// new list from a loaded Config, where ${VAR} is already expanded, so
// without this a save would bake the expanded values into every item it
// did not change. An item of next that equals an old item as written, or
// as Load expands it, is replaced by the old node, comments included. Each
// old node is used once. An item that matches neither is written as given.
func keepRawItems(old, next *yaml.Node) {
	if old.Kind != yaml.SequenceNode || next.Kind != yaml.SequenceNode {
		return
	}
	used := make([]bool, len(old.Content))
	kept := make([]bool, len(next.Content))
	// As-written matches go first, so a caller passing raw items back
	// (SetArchiveMapping) keeps each one where it put it.
	for _, expand := range []bool{false, true} {
		var candidates []*yaml.Node
		for _, item := range old.Content {
			if expand {
				item = expandedNode(item)
			}
			candidates = append(candidates, item)
		}
		for i, item := range next.Content {
			if kept[i] {
				continue
			}
			for j, c := range candidates {
				if !used[j] && c != nil && sameValue(c, item) {
					next.Content[i] = old.Content[j]
					used[j], kept[i] = true, true
					break
				}
			}
		}
	}
}

// expandedNode returns n as Load would read it: n's own YAML text with
// ${VAR} expanded, parsed again, so quoting rules apply as they do to the
// whole file. It returns nil if that text does not parse.
func expandedNode(n *yaml.Node) *yaml.Node {
	text, err := yaml.Marshal(n)
	if err != nil {
		return nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(expandEnv(string(text))), &doc); err != nil || len(doc.Content) == 0 {
		return nil
	}
	return doc.Content[0]
}

// sameValue compares two nodes by content, ignoring style, tags, comments
// and mapping key order.
func sameValue(a, b *yaml.Node) bool {
	if a.Kind != b.Kind || len(a.Content) != len(b.Content) {
		return false
	}
	switch a.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(a.Content); i += 2 {
			j := findKey(b, a.Content[i].Value)
			if j < 0 || !sameValue(a.Content[i+1], b.Content[j+1]) {
				return false
			}
		}
		return true
	case yaml.SequenceNode:
		for i := range a.Content {
			if !sameValue(a.Content[i], b.Content[i]) {
				return false
			}
		}
		return true
	default:
		return a.Value == b.Value
	}
}
