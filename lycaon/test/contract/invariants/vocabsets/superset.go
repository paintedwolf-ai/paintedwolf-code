package vocabsets

import (
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// paddedVocabExemptions lists concrete, justified exemptions for literal sets
// that strictly contain a declared vocabulary alongside additional entries.
// A stale row fails the contract.
var paddedVocabExemptions = []invariants.Exemption{
	{
		Key: copyIdentity(
			"lycaon/config/packs/painted-wolf/platform/tools/schemas/scan_pack.yaml",
			"/schema/properties/categories/items/enum",
			"sequence",
			"ScanCategory",
			[]string{"all", "container", "custom", "license", "lint", "sast", "sca", "secret", "security", "style", "types"},
		),
		Reason: "Pinned to api.AllScanCategoryValues() plus \"all\" by catalog-load/scan-tool-catalog-enums-match-the-wire.",
	},
	{
		Key: copyIdentity(
			"lycaon/internal/coordinator/batch/wire_phase_map.go",
			"=hostToWirePhase",
			"map",
			"CoordinatorBatchPhase",
			[]string{"closed", "dispatch", "integrate", "pre_dispatch", "synthesize"},
		),
		Reason: "Maps host scaffold phases including non-wire pre_dispatch to empty wire string while excluding unknown phases.",
	},
	{
		Key: copyIdentity(
			"lycaon/internal/await/outcome.go",
			"=outcomeFailed",
			"map",
			"TurnOutcomeKind",
			[]string{"canceled", "completed", "coverage_exceeded", "denied", "dismissed", "error", "expired", "failed", "interrupted", "kept", "matched", "message", "needs_decision", "notice", "redacted", "refused", "rejected", "resync", "revoked", "running", "satisfied", "source_lost", "timed_out", "unavailable", "unpublished"},
		),
		Reason: "Multi-domain await outcome failure classification spanning tool, turn, and approval outcome strings.",
	},
	{
		Key: copyIdentity(
			"lycaon/internal/await/outcome.go",
			"=outcomeFailed",
			"map",
			"InvocationStatus",
			[]string{"canceled", "completed", "coverage_exceeded", "denied", "dismissed", "error", "expired", "failed", "interrupted", "kept", "matched", "message", "needs_decision", "notice", "redacted", "refused", "rejected", "resync", "revoked", "running", "satisfied", "source_lost", "timed_out", "unavailable", "unpublished"},
		),
		Reason: "Multi-domain await outcome failure classification spanning tool, turn, and approval outcome strings.",
	},
	{
		Key: copyIdentity(
			"lycaon/internal/logoutline/template.go",
			"=templateStopwords",
			"map",
			"ScanGuidanceSeverity",
			[]string{"a", "accepted", "alert", "an", "and", "at", "by", "closed", "connection", "crit", "debug", "emerg", "error", "failed", "for", "from", "id", "in", "info", "invalid", "notice", "of", "on", "opened", "or", "password", "port", "publickey", "refused", "request", "session", "the", "to", "user", "warning", "with"},
		),
		Reason: "English log-outline stopword table coincidentally containing syslog level words.",
	},
	{
		Key: copyIdentity(
			"scripts/coordinator-benchmark/catalog_feed_search/families/cf09_presentation.py",
			"=_API_STATE_TO_GAP/dictionary",
			"dict",
			"SourceViewState",
			[]string{"complete", "completed", "failed", "limited", "ok", "preparing", "ready", "warming"},
		),
		Reason: "Benchmark presentation state-to-gap table spanning legacy and current API status strings.",
	},
	{
		Key: copyIdentity(
			"scripts/coordinator-benchmark/catalog_feed_search/families/cf05_generators.py",
			"generate_f04_case/=routes/tuple",
			"tuple",
			"SourceChangeOp",
			[]string{"copy", "create", "delete", "rename", "write"},
		),
		Reason: "Benchmark case generator route tuple exercising file operations including synthetic copy.",
	},
	{
		Key: copyIdentity(
			"scripts/coordinator-benchmark/portable_command/diagnostics.py",
			"=TERMINAL_STATES/frozenset()/set",
			"set",
			"TurnOutcomeKind",
			[]string{"canceled", "cancelled", "completed", "failed", "interrupted", "refused", "rejected"},
		),
		Reason: "Benchmark diagnostic terminal-state set spanning multiple spelling and outcome domains.",
	},
}

// isStrictSuperset reports whether members strictly contain every active value
// of v (V ⊊ s) and returns the extra elements (s \ V) sorted.
func isStrictSuperset(v *invariants.Vocabulary, members []string) (bool, []string) {
	if len(v.Values) < 2 || len(members) <= len(v.Values) {
		return false, nil
	}
	present := make(map[string]bool, len(members))
	for _, m := range members {
		present[m] = true
	}
	for val := range v.Values {
		if !present[val] {
			return false, nil
		}
	}
	var extra []string
	for _, m := range members {
		if !v.Values[m] {
			extra = append(extra, m)
		}
	}
	sort.Strings(extra)
	return len(extra) > 0, extra
}

// strictSupersetDomains returns the declared vocabularies that s strictly
// contains (V ⊊ s):
//   - If s.Domain resolves to a declared vocabulary (and, when grouped, an
//     actual declared group on that vocabulary), only that vocabulary is
//     checked (at any size |V| >= 2), excluding genuinely resolved different
//     declared domains.
//   - If s.Domain is empty, names an unknown vocabulary, or carries an
//     unrecognized group suffix on a real vocabulary, it must not evade
//     checks: every declared vocabulary of size |V| >= 3 is checked.
func strictSupersetDomains(vocabs *invariants.VocabIndex, s LiteralSet) []*invariants.Vocabulary {
	if s.NonSet != "" || completeProjection(vocabs, s) || isOperatorTokenSet(s.Members) {
		return nil
	}
	if s.Domain != "" {
		name, group, grouped := strings.Cut(s.Domain, ".")
		if resolved, ok := vocabs.ByName(name); ok && (!grouped || resolved.Groups[group] != nil) {
			if !resolved.IsAuthoritative(s.File) {
				if okSup, _ := isStrictSuperset(resolved, s.Members); okSup {
					return []*invariants.Vocabulary{resolved}
				}
			}
			return nil
		}
	}
	var out []*invariants.Vocabulary
	for _, v := range vocabs.All() {
		if len(v.Values) < 3 || v.IsAuthoritative(s.File) {
			continue
		}
		if okSup, _ := isStrictSuperset(v, s.Members); okSup {
			out = append(out, v)
		}
	}
	return out
}

func literalSetsDoNotPadDeclaredVocabularies(r *invariants.Run) {
	vocabs := r.Vocabularies()
	r.Expect(len(vocabs.All()), "declared vocabularies")
	sets := slices.Clone(allLiteralSets(r))
	checkCatalogTables(r, sets)
	checkPythonPolicyCodeValidations(vocabs, sets)
	verifySchemaConsumers(r, sets)
	verifyRequestFields(r, sets)
	workflowMirrors(r, sets)
	r.Expect(len(sets), "extracted literal string sets")

	type match struct {
		key   string
		site  LiteralSet
		vocab *invariants.Vocabulary
		extra []string
	}
	var found []match
	counts := map[string]int{}
	for _, s := range sets {
		for _, v := range strictSupersetDomains(vocabs, s) {
			_, extra := isStrictSuperset(v, s.Members)
			key := copyIdentity(s.File, s.Location, s.Shape, v.Name, s.Members)
			counts[key]++
			found = append(found, match{key: key, site: s, vocab: v, extra: extra})
		}
	}
	for _, m := range found {
		if !r.Exempt(reviewedCount(m.key, counts[m.key])) {
			s, v := m.site, m.vocab
			r.Report("%s:%d: %s %s literal set [%s] pads declared vocabulary %s (%s) with [%s] at %q",
				s.File, s.Line, s.Lang, s.Shape, strings.Join(s.Members, ","), v.Name, v.Source, strings.Join(m.extra, ","), s.Location)
		}
	}
}
