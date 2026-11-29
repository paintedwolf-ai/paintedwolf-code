package contract

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolvocab"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// backtickedNameMention matches a backtick-opened name in a call-like shape:
// closed span, JSON-call parenthesis, or a following flag. A longer name that
// merely starts with one of these (for example `editor_file` after `edit`)
// does not match, because the next character is not a boundary.
func backtickedNameMention(names []string) *regexp.Regexp {
	quoted := make([]string, 0, len(names))
	for _, name := range names {
		quoted = append(quoted, regexp.QuoteMeta(name))
	}
	return regexp.MustCompile("`(?:" + strings.Join(quoted, "|") + ")(?:`|\\(|\\s|$)")
}

func checkBannedMention(t *testing.T, mention *regexp.Regexp, label, corpus string) {
	t.Helper()
	loc := mention.FindStringIndex(corpus)
	if loc == nil {
		return
	}
	line := 1 + strings.Count(corpus[:loc[0]], "\n")
	lineEnd := strings.IndexByte(corpus[loc[0]:], '\n')
	shown := corpus[loc[0]:]
	if lineEnd >= 0 {
		shown = corpus[loc[0] : loc[0]+lineEnd]
	}
	t.Errorf("%s names a banned call at line %d: %q", label, line, shown)
}

// fullyRetiredTools derives the retired public tool names from the release
// retirement record that no shipped tool, operation or command program still
// answers to, in both spellings. UnreachableNames sees only registered names,
// so these need a direct check.
func fullyRetiredTools(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t), "schemas", "agent-public-retirements.json"))
	contractcheck.FailErr(t, "read retirement record", err)
	var record struct {
		Vocabularies struct {
			Tools map[string]json.RawMessage `json:"tools"`
		} `json:"vocabularies"`
	}
	contractcheck.FailErr(t, "decode retirement record", json.Unmarshal(raw, &record))
	language, err := toolcontract.ReadOnlyLanguageV1()
	contractcheck.FailErr(t, "load command language", err)
	programs := map[string]bool{}
	for _, name := range language.Language.RequiredCommands {
		programs[name] = true
	}
	catalog, _ := promptNameCatalog(t)
	var out []string
	for name := range record.Vocabularies.Tools {
		hyphen := strings.ReplaceAll(name, "_", "-")
		if len(toolvocab.ToolsIn(catalog, "`"+name+"`")) > 0 || programs[name] || programs[hyphen] {
			continue
		}
		out = append(out, name, hyphen)
	}
	if len(out) == 0 {
		t.Fatal("the retirement record yields no fully retired tool")
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func retiredToolMention(t *testing.T) *regexp.Regexp {
	t.Helper()
	return backtickedNameMention(fullyRetiredTools(t))
}
