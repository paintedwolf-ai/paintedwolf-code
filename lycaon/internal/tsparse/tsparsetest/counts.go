// Package tsparsetest reads the tree-sitter parses counted under one operation.
package tsparsetest

import (
	"strings"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/odvcencio/gotreesitter"
)

// Parses returns the parses of lang counted under operation.
func Parses(operation string, lang *gotreesitter.Language) int64 {
	return tsparse.Parses.Count(tsparse.ParseKey(operation, lang))
}

// Total returns the parses of every grammar counted under operation.
func Total(operation string) int64 {
	prefix := tsparse.ParseKey(operation, &gotreesitter.Language{})
	var total int64
	for key, n := range workcount.Snapshot()["tree_sitter_parses"] {
		if strings.HasPrefix(key, prefix) {
			total += n
		}
	}
	return total
}
