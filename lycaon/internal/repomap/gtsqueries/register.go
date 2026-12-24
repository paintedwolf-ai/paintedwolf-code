package gtsqueries

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/odvcencio/gotreesitter/grammars"

	"github.com/lycaon/lycaon/internal/helperprocess"
)

func init() {
	if !helperprocess.Entry(os.Args) {
		registerAll()
	}
}

func allCuratedQueries() map[string]string {
	merged := make(map[string]string, len(tagsQueries)+len(generalTagsQueries))
	for name, query := range tagsQueries {
		merged[name] = query
	}
	for name, query := range generalTagsQueries {
		merged[name] = query
	}
	return merged
}

// Digest names the queries of this build.
func Digest() string {
	queries := allCuratedQueries()
	hash := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(queries)) {
		_, _ = fmt.Fprintf(hash, "%d %s %d %s", len(name), name, len(queries[name]), queries[name])
	}
	return hex.EncodeToString(hash.Sum(nil)[:8])
}

func registerAll() {
	for name, query := range allCuratedQueries() {
		registerTagsQuery(name, query)
	}
}

func registerTagsQuery(name, tagsQuery string) {
	name = strings.TrimSpace(name)
	tagsQuery = strings.TrimSpace(tagsQuery)
	if name == "" || tagsQuery == "" {
		return
	}
	entry := grammars.DetectLanguageByName(name)
	if entry == nil {
		return
	}
	patched := *entry
	patched.TagsQuery = tagsQuery
	grammars.Register(patched)
}
