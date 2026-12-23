// Package denvocab names TypeScript constants for Den vocabulary generators.
package denvocab

import (
	"fmt"
	"regexp"
	"strings"
)

// Member pairs a generated constant key with its declared value.
type Member struct {
	Key   string
	Value string
}

var (
	acronymBoundaryPattern = regexp.MustCompile(`([A-Z]+)([A-Z][a-z])`)
	camelBoundaryPattern   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	nonAlnumPattern        = regexp.MustCompile(`[^A-Za-z0-9]+`)
)

// Key names a TypeScript constant for a schema or a member.
func Key(input string) string {
	s := acronymBoundaryPattern.ReplaceAllString(input, "${1}_${2}")
	s = camelBoundaryPattern.ReplaceAllString(s, "${1}_${2}")
	s = nonAlnumPattern.ReplaceAllString(s, "_")
	s = strings.Trim(s, "_")
	s = strings.ToUpper(s)
	if len(s) > 0 && s[0] >= '0' && s[0] <= '9' {
		s = "_" + s
	}
	return s
}

// Members preserves declaration order and rejects ambiguous names.
func Members(name string, values []string) ([]Member, error) {
	if len(values) == 0 {
		return nil, fmt.Errorf("schema %s has empty enum", name)
	}
	members := make([]Member, 0, len(values))
	seenKeys := make(map[string]string, len(values))
	seenValues := make(map[string]struct{}, len(values))
	for _, val := range values {
		if val == "" {
			return nil, fmt.Errorf("schema %s contains empty enum value", name)
		}
		if _, dup := seenValues[val]; dup {
			return nil, fmt.Errorf("schema %s contains duplicate enum value %q", name, val)
		}
		seenValues[val] = struct{}{}
		key := Key(val)
		if key == "" {
			return nil, fmt.Errorf("schema %s enum value %q produces empty key", name, val)
		}
		if prevVal, dupKey := seenKeys[key]; dupKey {
			return nil, fmt.Errorf("schema %s key collision %s between %q and %q", name, key, prevVal, val)
		}
		seenKeys[key] = val
		members = append(members, Member{Key: key, Value: val})
	}
	return members, nil
}
