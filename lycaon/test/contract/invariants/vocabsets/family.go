package vocabsets

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Family is the literal-vocabulary-set rule table across Go, TypeScript,
// Python, and YAML configuration.
var Family = invariants.Family{
	Name:       "vocab-sets",
	NeedsTypes: true,
	Invariants: []invariants.Invariant{
		{Name: "policy-selectors-follow-tool-schemas", Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs/painted-wolf")}, Check: policySelectorsFollowSchemas},
		{
			Name:    "policy-dependencies-follow-compiled-reads",
			Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs/painted-wolf")},
			Check:   policyDependenciesFollowReads,
		},
		{
			Name: "literal-sets-do-not-copy-declared-vocabularies",
			Anchors: []invariants.Anchor{
				invariants.Dir("docs/openapi/vocab"),
				invariants.Dir("lycaon/config/packs/painted-wolf"),
				invariants.Dir("lycaon-den/src"),
				invariants.Dir("scripts"),
			},
			Exempt: slices.Concat(vocabCopyExemptions, scannerChoices(), formatterPriorities(), independentConfiguration()),
			Check:  literalSetsDoNotCopyDeclaredVocabularies,
		},
		{
			Name: "literal-sets-do-not-duplicate-across-files",
			Anchors: []invariants.Anchor{
				invariants.Dir("lycaon/config"),
				invariants.Dir("lycaon-den/src"),
				invariants.Dir("scripts"),
			},
			Exempt: duplicateSetExemptions,
			Check:  literalSetsDoNotDuplicateAcrossFiles,
		},
	},
}

// vocabCopyExemptions lists concrete, justified exemptions for literal sets
// whose members happen to coincide with a declared vocabulary. A stale row
// fails the contract.
var vocabCopyExemptions = []invariants.Exemption{
	{Key: copyIdentity("lycaon-den/src/chat/session/thinking-activity-label.ts", "", "TaskScopeMode", []string{"read", "write"}), Reason: "ToolPartKind activity verbs describe the presentation of a call, independent of a worker's scope."},
	{Key: copyIdentity("lycaon-den/src/chat/session/thinking-activity-label.ts", "", "evidence-kinds", []string{"read", "write"}), Reason: "ToolPartKind activity verbs do not classify evidence."},
	{Key: copyIdentity("lycaon-den/src/settings/extensions/extensions-tab.ts", "", "EventTopic", []string{"project", "settings"}), Reason: "The two extension surfaces index tab choices, independent of event delivery."},
}

// duplicateSetExemptions lists concrete, justified exemptions for identical
// three-or-more-member literal sets appearing in multiple files. A stale row
// fails the contract.
var duplicateSetExemptions = []invariants.Exemption{
	{Key: duplicateIdentity([]string{"denied", "runtime", "socket", "workspace"}, "lycaon/internal/pythonruntime/wasi_imports.go", "scripts/portable-python/build-image.py"), Reason: "The builder and runtime independently reject incomplete WASI policy records. They read function membership from one shared declaration."},
	{Key: duplicateIdentity([]string{"add", "agent", "agent-pending", "current", "del", "match", "symbol", "window"}, "lycaon-den/src/components/source/annotations/overview-ruler-model.ts", "lycaon-den/src/components/source/annotations/overview-ruler.ts"), Reason: "OverviewKind is a closed local type. Priority and geometry are total projections with different outputs."},
	{Key: duplicateIdentity([]string{"briefing", "chat", "diff", "diffs", "image", "info", "text", "trust", "walk"}, "lycaon-den/src/files/components/files-pane-chrome.ts", "lycaon-den/src/files/documents/project-files-buffer-kind.ts"), Reason: "The pane chrome record covers the FileBufferKind union derived from the adjacent buffer catalog."},
	{Key: duplicateIdentity([]string{"detected", "retired", "tracked"}, "lycaon-den/src/components/source/secrets/secret-span-copy.ts", "lycaon-den/src/components/source/secrets/secret-span-decorations.ts"), Reason: "SecretSpanState covers every label and decoration class through independent total records."},
	{Key: duplicateIdentity([]string{"bottom", "left", "right", "top"}, "lycaon-den/src/components/first-time-tips/FirstTimeTipsLayer.tsx", "lycaon/internal/browser/measure_relations.go", "scripts/portable-python-qual/py10/verify-pdf-render.py"), Reason: "Tooltip placement, geometric relations and PDF layout have independent coordinate systems."},
}

// An exemption only covers the reviewed participants. A new file using the
// same members requires a fresh decision, as does removing an existing use.
func duplicateIdentity(members []string, paths ...string) string {
	sort.Strings(paths)
	return fmt.Sprintf("%q at %q", members, paths)
}

func copyIdentity(file, location, domain string, members []string) string {
	return fmt.Sprintf("%q %q %q %q", file, location, domain, members)
}

func allLiteralSets(r *invariants.Run) []LiteralSet {
	return invariants.Part(r.Corpus, "vocab-sets literal collections", func() ([]LiteralSet, error) {
		out := slices.Concat(
			extractGoSets(r),
			extractTSSets(r),
			extractPythonSets(r),
			extractYAMLSets(r),
		)
		return out, nil
	})
}

func collectionDomains(vocabs *invariants.VocabIndex, s LiteralSet) []*invariants.Vocabulary {
	if v, ok := vocabs.ByName(s.Domain); ok && s.Lang != "yaml" {
		if v.ContainsAll(s.Members) {
			return []*invariants.Vocabulary{v}
		}
	}
	return vocabs.Matching(s.Members)
}

func completeProjection(vocabs *invariants.VocabIndex, s LiteralSet) bool {
	name, group, grouped := strings.Cut(s.Domain, ".")
	v, ok := vocabs.ByName(name)
	if !ok {
		return false
	}
	values := v.Values
	if s.Lang == "yaml" {
		if !slices.Contains(v.ToolSchemas, s.File) {
			return false
		}
		if grouped {
			values = v.Groups[group]
		}
	} else if s.Lang == "ts" && s.Exhaustive && grouped {
		values = v.Groups[group]
	} else if !s.Exhaustive || grouped {
		return false
	}
	// Incomplete evidence is handled before postures run any gates.
	// Match the production floor table only if it covers every other
	// declared gate, and never gives missing evidence a posture floor.
	if s.Lang == "go" && s.File == "lycaon/internal/gate/posture.go" && s.Location == "=gateFloor" && s.Domain == "ApprovalGate" {
		if !values["incomplete_facts"] || len(s.Members)+1 != len(values) { return false }
		for _, member := range s.Members {
			if member == "incomplete_facts" || !values[member] { return false }
		}
		return true
	}
	if len(s.Members) != len(values) {
		return false
	}
	for _, member := range s.Members {
		if !values[member] {
			return false
		}
	}
	return true
}

func literalSetsDoNotCopyDeclaredVocabularies(r *invariants.Run) {
	vocabs := r.Vocabularies()
	r.Expect(len(vocabs.All()), "declared vocabularies")
	sets := allLiteralSets(r)
	r.Expect(len(sets), "extracted literal string sets")

	// Deduplicate identical (file, vocab, members) reports within a file while
	// preserving the first line number for clear diagnostics.
	seen := map[string]bool{}
	for _, s := range sets {
		if s.NonSet != "" || completeProjection(vocabs, s) {
			continue
		}
		matches := collectionDomains(vocabs, s)
		if len(matches) == 0 {
			continue
		}
		joined := strings.Join(s.Members, ",")
		for _, v := range matches {
			if v.IsAuthoritative(s.File) {
				continue
			}
			key := copyIdentity(s.File, s.Location, v.Name, s.Members)
			if seen[key] {
				continue
			}
			seen[key] = true
			if r.Exempt(key) {
				continue
			}
			r.Report("%s:%d: %s %s literal set [%s] duplicates declared vocabulary %s (%s) at %q",
				s.File, s.Line, s.Lang, s.Shape, joined, v.Name, v.Source, s.Location)
		}
	}
}

func literalSetsDoNotDuplicateAcrossFiles(r *invariants.Run) {
	vocabs := r.Vocabularies()
	sets := allLiteralSets(r)
	r.Expect(len(sets), "extracted literal string sets")

	type site struct {
		file string
		line int
	}
	byMembers := map[string]map[string]site{}
	members := map[string][]string{}
	for _, s := range sets {
		if s.NonSet != "" || completeProjection(vocabs, s) || len(s.Members) < 3 || isOperatorTokenSet(s.Members) {
			continue
		}
		// Skip sets inside a vocabulary's own authoritative source/loader.
		authoritative := false
		for _, v := range collectionDomains(vocabs, s) {
			if v.IsAuthoritative(s.File) {
				authoritative = true
				break
			}
		}
		if authoritative {
			continue
		}
		key := fmt.Sprintf("%q", s.Members)
		members[key] = s.Members
		files := byMembers[key]
		if files == nil {
			files = map[string]site{}
			byMembers[key] = files
		}
		prev, exists := files[s.File]
		if !exists || s.Line < prev.line {
			files[s.File] = site{file: s.File, line: s.Line}
		}
	}

	keys := make([]string, 0, len(byMembers))
	for k, files := range byMembers {
		if len(files) >= 2 {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	for _, key := range keys {
		files := byMembers[key]
		paths := make([]string, 0, len(files))
		for path := range files {
			paths = append(paths, path)
		}
		if r.Exempt(duplicateIdentity(members[key], paths...)) {
			continue
		}
		locs := make([]string, 0, len(files))
		for _, st := range files {
			locs = append(locs, fmt.Sprintf("%s:%d", st.file, st.line))
		}
		sort.Strings(locs)
		r.Report("literal set [%s] is duplicated across %d files: %s",
			strings.Join(members[key], ","), len(locs), strings.Join(locs, ", "))
	}
}
