package config

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// commentedKeyRe matches a commented-out example line such as
// "  # queueEnabled: true" and captures the indent and the rest. Exactly one
// space follows the "#", so prose indented further inside a comment block is
// not mistaken for a key.
var commentedKeyRe = regexp.MustCompile(`^( *)# ([A-Za-z][A-Za-z0-9]*:(?: (?:["'\[{]\S.*|true|false|-?\d+))?)$`)

// TestExampleConfigHasEveryKey: every yaml key of Config appears in
// config.example.yaml, either set or as a commented-out "# key: value" line,
// at its own place in the nesting.
func TestExampleConfigHasEveryKey(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	for i, l := range lines {
		lines[i] = commentedKeyRe.ReplaceAllString(l, "$1$2")
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(strings.Join(lines, "\n")), &doc); err != nil {
		t.Fatalf("parse config.example.yaml with commented keys enabled: %v", err)
	}
	checkExampleKeys(t, reflect.TypeFor[Config](), doc, "")
}

func checkExampleKeys(t *testing.T, typ reflect.Type, node map[string]any, prefix string) {
	t.Helper()
	for i := range typ.NumField() {
		f := typ.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "" || name == "-" {
			continue
		}
		key := prefix + name
		v, ok := node[name]
		if !ok {
			t.Errorf("config.example.yaml is missing %s", key)
			continue
		}
		switch ft := f.Type; {
		case ft.Kind() == reflect.Struct:
			child, _ := v.(map[string]any)
			checkExampleKeys(t, ft, child, key+".")
		case ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.Struct:
			list, _ := v.([]any)
			if len(list) == 0 {
				t.Errorf("config.example.yaml: %s needs an example entry", key)
				continue
			}
			child, _ := list[0].(map[string]any)
			checkExampleKeys(t, ft.Elem(), child, key+"[].")
		}
	}
}
