package fileoutline

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// analysisRules covers what the registered grammars do not: the regex and
// line-format passes, and the declarations projected from a Result. Raise it
// when one of them changes.
const analysisRules = "2"

// AnalysisVersion identifies everything that decides the analysis of given
// source bytes: the rules here, the parser, and each registered grammar with
// its tags query. Results stored under another version are stale.
func AnalysisVersion() string {
	digest := sha256.New()
	_, _ = fmt.Fprintf(digest, "%s\x00%s\x00", analysisRules, parserVersion())
	entries := grammars.AllLanguages()
	slices.SortFunc(entries, func(a, b grammars.LangEntry) int { return strings.Compare(a.Name, b.Name) })
	tables := grammarTables()
	for _, entry := range entries {
		_, _ = fmt.Fprintf(digest, "%s\x00%x\x00%s\x00", entry.Name, tables[entry.Name], entry.TagsQuery)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

var processAnalysisVersion = sync.OnceValue(AnalysisVersion)

// grammarTables digests the embedded parse tables, which are fixed per build.
var grammarTables = sync.OnceValue(func() map[string][sha256.Size]byte {
	tables := map[string][sha256.Size]byte{}
	for _, entry := range grammars.AllLanguages() {
		if blob := grammars.BlobByName(entry.Name); blob != nil {
			tables[entry.Name] = sha256.Sum256(blob)
		}
	}
	return tables
})

func parserVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	parser := reflect.TypeFor[gotreesitter.Parser]().PkgPath()
	for _, module := range info.Deps {
		if module.Path == parser {
			return module.Version
		}
	}
	return ""
}
