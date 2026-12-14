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
		{
			Name: "literal-sets-do-not-copy-declared-vocabularies",
			Anchors: []invariants.Anchor{
				invariants.Dir("docs/openapi/vocab"),
				invariants.Dir("lycaon/config/packs/painted-wolf"),
				invariants.Dir("lycaon-den/src"),
				invariants.Dir("scripts"),
			},
			Exempt: vocabCopyExemptions,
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
var vocabCopyExemptions = []invariants.Exemption{}

// duplicateSetExemptions lists concrete, justified exemptions for identical
// three-or-more-member literal sets appearing in multiple files. A stale row
// fails the contract.
var duplicateSetExemptions = []invariants.Exemption{}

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
	v, ok := vocabs.ByName(s.Domain)
	if !ok || len(s.Members) != len(v.Values) {
		return false
	}
	if !s.Exhaustive && !(s.Lang == "yaml" && slices.Contains(v.ToolSchemas, s.File)) {
		return false
	}
	for _, member := range s.Members {
		if !v.Values[member] {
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
			key := s.File + ":" + v.Name + ":" + joined
			if seen[key] {
				continue
			}
			seen[key] = true
			if r.Exempt(key) {
				continue
			}
			r.Report("%s:%d: %s %s literal set [%s] duplicates declared vocabulary %s (%s)",
				s.File, s.Line, s.Lang, s.Shape, joined, v.Name, v.Source)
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
	byMembers := map[string]map[string]site{} // joined -> file -> earliest site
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
		key := strings.Join(s.Members, "\x00")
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
		if r.Exempt(key) {
			continue
		}
		files := byMembers[key]
		locs := make([]string, 0, len(files))
		for _, st := range files {
			locs = append(locs, fmt.Sprintf("%s:%d", st.file, st.line))
		}
		sort.Strings(locs)
		r.Report("literal set [%s] is duplicated across %d files: %s",
			strings.ReplaceAll(key, "\x00", ","), len(locs), strings.Join(locs, ", "))
	}
}
