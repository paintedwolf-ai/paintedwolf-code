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
			Exempt: slices.Concat(vocabCopyExemptions, scannerChoices(), independentUses(), formatterPriorities(), independentConfiguration()),
			Check:  literalSetsDoNotCopyDeclaredVocabularies,
		},
		{
			Name: "literal-sets-do-not-duplicate-across-files",
			Anchors: []invariants.Anchor{
				invariants.Dir("lycaon/config"),
				invariants.Dir("lycaon-den/src"),
				invariants.Dir("scripts"),
			},
			Exempt: slices.Concat(duplicateSetExemptions, detectorChoices()),
			Check:  literalSetsDoNotDuplicateAcrossFiles,
		},
	},
}

// vocabCopyExemptions lists concrete, justified exemptions for literal sets
// whose members happen to coincide with a declared vocabulary. A stale row
// fails the contract.
var vocabCopyExemptions = []invariants.Exemption{
	{Key: copyIdentity("lycaon-den/src/chat/session/thinking-activity-label.ts", "KIND_RUNNING_VERBS", "TaskScopeMode", []string{"read", "write"}), Reason: "ToolPartKind activity verbs describe the presentation of a call, independent of a worker's scope."},
	{Key: copyIdentity("lycaon-den/src/chat/session/thinking-activity-label.ts", "KIND_RUNNING_VERBS", "evidence-kinds", []string{"read", "write"}), Reason: "ToolPartKind activity verbs do not classify evidence."},
	{Key: copyIdentity("lycaon-den/src/settings/extensions/extensions-tab.ts", "DEFAULT_TAB", "EventTopic", []string{"project", "settings"}), Reason: "The two extension surfaces index tab choices, independent of event delivery."},
	{Key: copyIdentity("lycaon-den/src/settings/extensions/extensions-tab.ts", "lastTabBySurface", "EventTopic", []string{"project", "settings"}), Reason: "Per-surface tab choices are local state indexed by ExtensionsSurface."},
	{Key: copyIdentity("lycaon-den/src/platform/windows/window-chrome-layout.ts", "WINDOW_CHROME_SIDES", "BrowserButton", []string{"left", "right"}), Reason: "Desktop control placement is independent of mouse input."},
}

// duplicateSetExemptions lists concrete, justified exemptions for identical
// three-or-more-member literal sets appearing in multiple files. A stale row
// fails the contract.
var duplicateSetExemptions = []invariants.Exemption{
	{Key: duplicateIdentity([]string{"127.0.0.1", "::1", "localhost"}, "lycaon-den/src/settings/mcp/mcp-http-url.ts", "scripts/harness/manual.py"), Reason: "The manual harness accepts one literal IPv4 loopback address. MCP accepts all parsed loopback addresses."},
	{Key: duplicateIdentity([]string{"ai-pricing-fyi", "litellm", "models-dev"}, "lycaon-den/src/api/mocks/handlers.ts", "lycaon/internal/pricing/source.go"), Reason: "A simulated installation may expose any subset of price sources independently of host factory registration."},
	{Key: duplicateIdentity([]string{"gone", "selector", "text"}, "lycaon/internal/browser/action.go", "lycaon/internal/browser/action_fields.go"), Reason: "TestWaitForDrivesEveryAcceptedField verifies each admitted wait field and the corresponding typed value sent to the browser."},
	{Key: duplicateIdentity([]string{"label", "role", "selector", "testid", "text"}, "lycaon/internal/browser/action.go", "lycaon/internal/browser/action_fields.go", "lycaon/internal/toolpresentation/actions.go"), Reason: "TestLocatorFieldsReachDriverAndActionTitle checks both schemas against every JSON key, driver value and available title. Titles prefer label while the driver prefers testid."},
	{Key: duplicateIdentity([]string{"image/gif", "image/jpeg", "image/png", "image/webp"}, "lycaon/internal/browser/asset_fetch.go", "lycaon/internal/llm/providerwire/image_content.go", "lycaon/internal/promptattach/format/tables.go", "lycaon/internal/visual/raster_size.go"), Reason: "Browser sniffing, provider transport, prompt intake and dimension checks admit formats independently. A new decoder alone grants no transport or attachment permission."},
	{Key: duplicateIdentity([]string{"licenses", "notices", "open source"}, "lycaon-den/src/settings/settings-registry.ts", "lycaon/config/packs/painted-wolf/platform/contributions/commands/help-third-party-software.yaml#/keywords"), Reason: "Settings must stay searchable before the installed command frame is available."},
	{Key: duplicateIdentity([]string{"video/mp4", "video/quicktime", "video/webm"}, "lycaon-den/src/api/mocks/fixtures.ts", "lycaon/internal/promptattach/format/tables.go"), Reason: "A sample client attachment limit can differ from the server format policy."},
	{Key: duplicateIdentity([]string{"denied", "runtime", "socket", "workspace"}, "lycaon/internal/pythonruntime/wasi_imports.go", "scripts/portable-python/build-image.py"), Reason: "The builder and runtime independently reject incomplete WASI policy records. They read function membership from one shared declaration."},
	{Key: duplicateIdentity([]string{"add", "agent", "agent-pending", "current", "del", "match", "symbol", "window"}, "lycaon-den/src/components/source/annotations/overview-ruler-model.ts", "lycaon-den/src/components/source/annotations/overview-ruler.ts"), Reason: "OverviewKind is a closed local type. Priority and geometry are total projections with different outputs."},
	{Key: duplicateIdentity([]string{"briefing", "chat", "diff", "diffs", "image", "info", "text", "trust", "walk"}, "lycaon-den/src/files/components/files-pane-chrome.ts", "lycaon-den/src/files/documents/project-files-buffer-kind.ts"), Reason: "The pane chrome record covers the FileBufferKind union derived from the adjacent buffer catalog."},
	{Key: duplicateIdentity([]string{"bottom", "left", "right", "top"}, "lycaon-den/src/components/first-time-tips/FirstTimeTipsLayer.tsx", "lycaon/internal/browser/measure_relations.go", "scripts/portable-python-qual/py10/verify-pdf-render.py"), Reason: "Tooltip placement, geometric relations and PDF layout have independent coordinate systems."},
}

// A duplicate exemption binds all participating lexical uses, not lines.
// Two uses at the same binding are two participants, even in one file.
func participant(file, binding, shape string) string {
	return fmt.Sprintf("%q %q %q", file, binding, shape)
}

func yamlParticipants(members []string, paths ...string) string {
	for i, path := range paths {
		file, location, _ := strings.Cut(path, "#")
		paths[i] = participant(file, location, "sequence")
	}
	return duplicateIdentity(members, paths...)
}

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
	sets := slices.Clone(allLiteralSets(r))
	checkCatalogTables(r, sets)
	r.Expect(len(sets), "extracted literal string sets")

	// A reviewed role can cover only one occurrence of this binding.
	used := map[string]bool{}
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
			if !used[key] && r.Exempt(key) {
				used[key] = true
				continue
			}
			r.Report("%s:%d: %s %s literal set [%s] duplicates declared vocabulary %s (%s) at %q",
				s.File, s.Line, s.Lang, s.Shape, joined, v.Name, v.Source, s.Location)
		}
	}
}

func literalSetsDoNotDuplicateAcrossFiles(r *invariants.Run) {
	vocabs := r.Vocabularies()
	sets := slices.Clone(allLiteralSets(r))
	checkCatalogTables(r, sets)
	verifySchemaConsumers(r, sets)
	r.Expect(len(sets), "extracted literal string sets")

	for _, issue := range detectionPairs(r, sets) {
		r.Report("%s", issue)
	}

	byMembers := map[string][]LiteralSet{}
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
		byMembers[key] = append(byMembers[key], s)
	}

	keys := make([]string, 0, len(byMembers))
	for k, files := range byMembers {
		participants := map[string]bool{}
		for _, entry := range files {
			participants[entry.File] = true
		}
		if len(participants) >= 2 {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	for _, key := range keys {
		files := byMembers[key]
		paths := make([]string, 0, len(files))
		for _, site := range files {
			paths = append(paths, participant(site.File, site.Location, site.Shape))
		}
		if r.Exempt(duplicateIdentity(members[key], paths...)) {
			continue
		}
		locs := make([]string, 0, len(files))
		distinct := map[string]bool{}
		for _, st := range files {
			distinct[st.File] = true
			locs = append(locs, fmt.Sprintf("%s:%d %q %q", st.File, st.Line, st.Location, st.Shape))
		}
		sort.Strings(locs)
		r.Report("literal set [%s] is duplicated across %d files: %s",
			strings.Join(members[key], ","), len(distinct), strings.Join(locs, ", "))
	}
}
