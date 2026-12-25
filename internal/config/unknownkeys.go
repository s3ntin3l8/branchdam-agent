package config

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"

	"gopkg.in/yaml.v3"
)

// unknownFieldRe matches yaml.v3's KnownFields(true) report for a key no
// struct field takes.
var unknownFieldRe = regexp.MustCompile(`^line (\d+): field (.*) not found in type \S+$`)

// unknownKeyProblems decodes data a second time, strictly, and returns one
// advisory Problem per key Config has no field for -- a typo, or a key
// under the wrong section, which the ordinary decode drops silently. A
// warning, never an error: a config written for an older or newer agent
// must still load. The result of this decode is discarded.
func unknownKeyProblems(data []byte) []Problem {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	var typeErr *yaml.TypeError
	if !errors.As(dec.Decode(new(Config)), &typeErr) {
		return nil
	}
	var problems []Problem
	for _, msg := range typeErr.Errors {
		// Anything else is a value error, which quotes the value and
		// already failed Load's first decode.
		m := unknownFieldRe.FindStringSubmatch(msg)
		if m == nil {
			continue
		}
		problems = append(problems, Problem{
			Field:    m[2],
			Severity: SeverityWarning,
			Message:  fmt.Sprintf("unknown key on line %s of the config file, ignored -- check its spelling and the section it is under", m[1]),
		})
	}
	return problems
}
