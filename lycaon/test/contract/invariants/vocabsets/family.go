package vocabsets

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var denRoots = []string{"lycaon-den/src", "lycaon-den/shared"}

func literalSetAnchors() []invariants.Anchor {
	anchors := []invariants.Anchor{
		invariants.Dir("docs/openapi/vocab"),
		invariants.Dir("lycaon/config/packs/painted-wolf"),
		invariants.Dir("scripts"),
	}
	for _, root := range denRoots {
		anchors = append(anchors, invariants.Dir(root))
	}
	return anchors
}

// Family is the literal-vocabulary-set rule table across Go, TypeScript,
// Python, and YAML configuration.
var Family = invariants.Family{
	Name: "vocab-sets",
	Invariants: []invariants.Invariant{
		{Name: "policy-selectors-follow-tool-schemas", Claim: "Shipped rules select only declared tools and use a declared group instead of repeating its members.", Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs/painted-wolf")}, Check: policySelectorsFollowSchemas},
		{
			Name:    "policy-dependencies-follow-compiled-reads",
			Claim:   "A shipped rule lists exactly the facts that its compiled condition and next steps read.",
			Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs/painted-wolf")},
			Check:   policyDependenciesFollowReads,
		},
		{
			Name:    "literal-sets-do-not-copy-declared-vocabularies",
			Claim:   "A set of values that a vocabulary declares is read from that vocabulary, so the two cannot drift.",
			Anchors: literalSetAnchors(),
			Exempt:  slices.Concat(vocabCopyExemptions, scannerChoices(), independentUses(), formatterPriorities(), independentConfiguration()),
			Check:   literalSetsDoNotCopyDeclaredVocabularies,
		},
		{
			Name:    "literal-sets-do-not-pad-declared-vocabularies",
			Claim:   "No literal set adds undeclared values to a declared vocabulary.",
			Anchors: literalSetAnchors(),
			Exempt:  paddedVocabExemptions,
			Check:   literalSetsDoNotPadDeclaredVocabularies,
		},
		{
			Name:    "literal-sets-do-not-duplicate-across-files",
			Claim:   "A set of three or more values used in several files has one declaration.",
			Anchors: literalSetAnchors(),
			Exempt:  slices.Concat(duplicateSetExemptions, detectorChoices(), independentRoles()),
			Check:   literalSetsDoNotDuplicateAcrossFiles,
		},
	},
}

// vocabCopyExemptions lists concrete, justified exemptions for literal sets
// whose members happen to coincide with a declared vocabulary. A stale row
// fails the contract.
var vocabCopyExemptions = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: copyIdentity("lycaon-den/src/chat/session/thinking-activity-label.ts", "KIND_RUNNING_VERBS", "record", "TaskScopeMode", []string{"read", "write"}), Reason: "ToolPartKind activity verbs describe the presentation of a call, independent of a worker's scope."},
	{Call: "check", Finding: "violation", Key: copyIdentity("lycaon-den/src/chat/session/thinking-activity-label.ts", "KIND_RUNNING_VERBS", "record", "evidence-kinds", []string{"read", "write"}), Reason: "ToolPartKind activity verbs do not classify evidence."},
	{Call: "check", Finding: "violation", Key: copyIdentity("lycaon-den/src/settings/extensions/extensions-tab.ts", "DEFAULT_TAB", "typed-record", "EventTopic", []string{"project", "settings"}), Reason: "The two extension surfaces index tab choices, independent of event delivery."},
	{Call: "check", Finding: "violation", Key: copyIdentity("lycaon-den/src/settings/extensions/extensions-tab.ts", "lastTabBySurface", "typed-record", "EventTopic", []string{"project", "settings"}), Reason: "Per-surface tab choices are local state indexed by ExtensionsSurface."},
	{Call: "check", Finding: "violation", Key: copyIdentity(platformTools+"record-relations.yaml", "/relations/workers/released_reads/pack_board/0/only/detail_level", "sequence", "BoardDetailLevel", []string{"compact", "status"}), Reason: "These levels of an earlier call are answered by the same columns. The levels a board can be rendered at do not decide that."},
	{Call: "check", Finding: "violation", Key: copyIdentity(platformTools+"record-relations.yaml", "/relations/workers/released_reads/pack_board/1/only/detail_level", "sequence", "BoardDetailLevel", []string{"forensic", "full"}), Reason: "These levels of an earlier call are answered by the same columns. The levels a board can be rendered at do not decide that."},
	{Call: "check", Finding: "violation", Key: copyIdentity("lycaon-den/src/platform/windows/window-chrome-layout.ts", "WINDOW_CHROME_SIDES", "array", "BrowserButton", []string{"left", "right"}), Reason: "Desktop control placement is independent of mouse input."},
}

// duplicateSetExemptions lists concrete, justified exemptions for identical
// three-or-more-member literal sets appearing in multiple files. A stale row
// fails the contract.
var duplicateSetExemptions = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{".db", ".sqlite", ".sqlite3"},
		participant("scripts/coordinator-benchmark/wea/canary.py", "scan_for_canaries/for_statement/for_statement/comparison_operator/set", "set"),
		participant("scripts/linux_release/installed_cases/desktop_low_disk.py", "_find_sqlite_databases/for_statement/for_statement/comparison_operator/set", "set"),
	), Reason: "The canary chooses a read-only row scan by lowercased suffix. Installed low-disk integrity discovery also probes file headers, including extensionless stores."},
	{Call: "check", Finding: "violation", Key: yamlParticipants([]string{"attempts", "model", "provider_id", "status"},
		stockPacks+"platform/host/user-notices/provider_overloaded.yaml#/context_schema/optional",
		stockPacks+"platform/host/user-notices/provider_rate_limited.yaml#/context_schema/optional",
		stockPacks+"platform/host/user-notices/provider_server_error.yaml#/context_schema/optional",
	), Reason: "TestProviderHTTPNoticeContexts checks every optional field against full and sparse typed failures projected through the same providerHTTPContext."},
	{Call: "check", Finding: "violation", Key: yamlParticipants([]string{"action", "completed_step", "conflicts", "not_put_back", "observation", "put_back", "restore", "stash_step", "status"},
		stockPacks+"platform/host/user-notices/git_state_changed.yaml#/context_schema/optional",
		stockPacks+"platform/host/user-notices/worktree_not_found.yaml#/context_schema/optional",
		stockPacks+"platform/host/user-notices/worktree_unavailable.yaml#/context_schema/optional",
	), Reason: "One stash failure answers with any of these codes and the same details. The handler error rule checks each notice against the details it receives."},
	{Call: "check", Finding: "violation", Key: yamlParticipants([]string{"blocker", "path", "repo_id", "root_id", "worktree_id"},
		stockPacks+"platform/host/user-notices/worktree_dirty.yaml#/context_schema/client",
		stockPacks+"platform/host/user-notices/worktree_dirty.yaml#/context_schema/optional",
		stockPacks+"platform/host/user-notices/worktree_save_conflict.yaml#/context_schema/required",
		stockPacks+"platform/host/user-notices/worktree_save_pending.yaml#/context_schema/required",
		stockPacks+"platform/host/user-notices/worktree_unsaved_edits.yaml#/context_schema/required",
	), Reason: "Each cause that blocks a worktree removal has its own next step, and Den opens the same place for all of them. The handler error rule checks each notice against the details it receives."},
	{Call: "check", Finding: "violation", Key: yamlParticipants([]string{"blocker", "repo_id", "root_id", "worktree_id"},
		stockPacks+"platform/host/user-notices/worktree_save_conflict.yaml#/context_schema/client",
		stockPacks+"platform/host/user-notices/worktree_save_pending.yaml#/context_schema/client",
		stockPacks+"platform/host/user-notices/worktree_unsaved_edits.yaml#/context_schema/client",
	), Reason: "These notices name the path themselves and leave the same place for Den to open. Validation refuses a client fact that the notice also says."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"limit_id", "maximum", "observed"},
		participant(stockPacks+"platform/host/user-notices/approval_capacity_exceeded.yaml", "/context_schema/optional", "sequence"),
		participant("lycaon/internal/tools/native/search/invocation.go", "patternRejection=data", "map"),
	), Reason: "Approval capacity user notices and search pattern budget rejections independently report limit telemetry with the same three field names."},
	{Call: "check", Finding: "violation", Key: yamlParticipants([]string{"chmod", "chown", "delete", "git_checkout", "git_commit", "git_merge", "git_restore", "git_stash", "secret_*", "write"},
		stockPacks+"plan/tools/profiles/plan_review_readonly.yaml#/deny_tools",
		stockPacks+"platform/tools/profiles/explore_readonly.yaml#/deny_tools",
		stockPacks+"platform/tools/profiles/worker_readonly.yaml#/deny_tools",
	), Reason: "Plan review, exploration and worker execution grant permissions independently. TestProfileDenialsAtNativeBoundary checks each against the native catalog, including wildcard denies under open access."},
	{Call: "check", Finding: "violation", Key: yamlParticipants([]string{"decision_requests.insert", "deliveries.insert", "notes.insert", "shared_findings.insert"},
		stockPacks+"plan/tools/profiles/plan_review_readonly.yaml#/record_write_operations",
		stockPacks+"plan/tools/profiles/plan_write_only.yaml#/record_write_operations",
		stockPacks+"platform/tools/profiles/explore_readonly.yaml#/record_write_operations",
		stockPacks+"web-research/tools/profiles/web_research.yaml#/record_write_operations",
	), Reason: "Each profile grants the rows that its workers may write on its own. Widening one must never widen another."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"await-host-condition", "loopback-probe", "register-subscription", "session-owned-process-control"},
		participant("lycaon/internal/toolcontract/command_effects.go", "=commandTokens", "slice"),
		participant(stockPacks+"implement/tools/profiles/implement.yaml", "/command_tokens", "sequence"),
		participant(stockPacks+"plan/tools/profiles/plan_review_readonly.yaml", "/command_tokens", "sequence"),
		participant(stockPacks+"plan/tools/profiles/plan_write_only.yaml", "/command_tokens", "sequence"),
		participant(stockPacks+"platform/tools/profiles/coordinator.yaml", "/command_tokens", "sequence"),
		participant(stockPacks+"platform/tools/profiles/editor_file.yaml", "/command_tokens", "sequence"),
		participant(stockPacks+"platform/tools/profiles/explore_readonly.yaml", "/command_tokens", "sequence"),
		participant(stockPacks+"platform/tools/profiles/worker_readonly.yaml", "/command_tokens", "sequence"),
	), Reason: "Each profile grants its command tokens on its own. A new token must reach no profile until that profile names it."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"cited_evidence", "cited_urls", "verdict"},
		participant("lycaon/internal/workflow/runrows/columns.go", "*prepared.read", "slice"),
		participant(stockPacks+"platform/tools/record-relations.yaml", "/relations/verdicts/untrusted", "sequence"),
	), Reason: "The relation marks text that a worker may have written. The writer takes the columns an operation can set, which need not stay the same."},
	{Call: "check", Finding: "violation", Key: yamlParticipants([]string{"about", "name", "reason", "round", "state"},
		stockPacks+"platform/host/next-steps/REVIEW_OF_NOT_ADMITTED.yaml#/steps/0/columns",
		stockPacks+"platform/tools/record-relations.yaml#/relations/workers/released_reads/pack_board/0/select",
	), Reason: "A refusal names the columns that help with it. The other list is fixed by what an earlier call returned."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"linux", "macos", "windows"},
		participant("lycaon/cmd/codegen-dependency-inventory/manifests.go", "targetLabel", "map"),
		participant("lycaon/internal/hostos/conventions.go", "=conventions", "map"),
	), Reason: "Cargo target labels fall back to the supplied OS for any unknown target. They do not declare which hosts the product supports."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"all_proxy", "ftp_proxy", "http_proxy", "https_proxy", "no_proxy", "output", "scratch"},
		participant("lycaon/internal/db/migrations/folder_variables.go", "=folderVarReserved", "map"),
		participant("lycaon/internal/project/labels.go", "=reservedVarKeys", "map"),
	), Reason: "Frozen folder-variable conversion must reproduce historical keys if current project label reservations change."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"access", "path", "tree"},
		participant("lycaon/internal/approvals/approval_grants.go", "populatePathSubject=details", "map"),
		participant("lycaon/internal/db/migrations/grantrewrite/path_grant_record.go", "rewritePathListDelta", "map"),
		participant("lycaon/internal/db/migrations/grantrewrite/path_grant_record.go", "rewriteGrantedPathDelta", "map"),
		participant("lycaon/internal/db/migrations/grantrewrite/path_grant_record.go", "rewriteLegacyGenericGrant=pred[\"path\"]", "map"),
		participant("lycaon/internal/db/migrations/grantrewrite/path_grant_record.go", "rewriteLegacyGenericGrant=pred[\"path\"]", "map"),
		participant("lycaon/internal/db/migrations/grantrewrite/path_grant_record.go", "rewriteLegacyGenericGrant=pred[\"path\"]", "map"),
	), Reason: "The path grant rewrite emits a frozen storage schema for five legacy inputs, independent of the current grant subject."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"127.0.0.1", "::1", "localhost"},
		participant("lycaon-den/src/settings/mcp/mcp-http-url.ts", "LOOPBACK_HOSTS/new Set", "array"),
		participant("scripts/harness/manual.py", "Client/__init__/comparison_operator/tuple", "tuple"),
	), Reason: "The manual harness accepts one literal IPv4 loopback address. MCP accepts all parsed loopback addresses."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"gone", "selector", "text"},
		participant("lycaon/internal/browser/action.go", "CaptureAction.waitForArgs", "map"),
		participant("lycaon/internal/browser/action_fields.go", "=stepKinds/browserStepWaitFor/fields", "slice"),
	), Reason: "TestWaitForDrivesEveryAcceptedField verifies each admitted wait field and the corresponding typed value sent to the browser."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"label", "role", "selector", "testid", "text"},
		participant("lycaon/internal/browser/action.go", "ActionLocator.driverArgs", "map"),
		participant("lycaon/internal/browser/action_fields.go", "=locatorFields", "slice"),
		participant("lycaon/internal/toolpresentation/actions.go", "actionLocator", "slice"),
	), Reason: "TestLocatorFieldsReachDriverAndActionTitle checks both schemas against every JSON key, driver value and available title. Titles prefer label while the driver prefers testid."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"image/gif", "image/jpeg", "image/png", "image/webp"},
		participant("lycaon/internal/browser/asset_fetch.go", "=assetRasterMIMEs", "map"),
		participant("lycaon/internal/llm/providerwire/image_content.go", "=wireImageMimes", "map"),
		participant("lycaon/internal/promptattach/format/tables.go", "=rasterMIME", "map"),
		participant("lycaon/internal/visual/raster_size.go", "=sizedRasterMimes", "map"),
	), Reason: "Browser sniffing, provider transport, prompt intake and dimension checks admit formats independently. A new decoder alone grants no transport or attachment permission."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"licenses", "notices", "open source"},
		participant("lycaon-den/src/settings/settings-registry.ts", "SETTING_SPECS[third-party-software].keywords", "array"),
		participant("lycaon/config/packs/painted-wolf/platform/contributions/commands/help-third-party-software.yaml", "/keywords", "sequence"),
	), Reason: "Settings must stay searchable before the installed command frame is available."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"video/mp4", "video/quicktime", "video/webm"},
		participant("lycaon-den/src/api/mocks/fixtures.ts", "mockAttachmentCapabilities.video_mime_types", "array"),
		participant("lycaon/internal/promptattach/format/tables.go", "=videoMIME", "map"),
	), Reason: "A sample client attachment limit can differ from the server format policy."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"denied", "runtime", "socket", "workspace"},
		participant("lycaon/internal/pythonruntime/wasi_imports.go", "parseWASIImports=remaining", "map"),
		participant("scripts/portable-python/build-image.py", "load_wasi_imports/=remaining/set", "set"),
	), Reason: "The builder and runtime independently reject incomplete WASI policy records. They read function membership from one shared declaration."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"add", "agent", "agent-pending", "current", "del", "match", "symbol", "window"},
		participant("lycaon-den/src/components/source/annotations/overview-ruler-model.ts", "OVERVIEW_KIND_PRIORITY", "typed-record"),
		participant("lycaon-den/src/components/source/annotations/overview-ruler-model.ts", "OVERVIEW_KIND_HEIGHT", "typed-record"),
		participant("lycaon-den/src/components/source/annotations/overview-ruler.ts", "LANE", "typed-record"),
	), Reason: "OverviewKind is a closed local type. Priority and geometry are total projections with different outputs."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"briefing", "chat", "diff", "diffs", "image", "info", "text", "trust", "walk"},
		participant("lycaon-den/src/files/components/files-pane-chrome.ts", "PANE_CHROME", "typed-record"),
		participant("lycaon-den/src/files/documents/project-files-buffer-kind.ts", "FILE_BUFFER_KINDS", "array"),
	), Reason: "The pane chrome record covers the FileBufferKind union derived from the adjacent buffer catalog."},
	{Call: "check", Finding: "violation", Key: duplicateIdentity([]string{"bottom", "left", "right", "top"},
		participant("lycaon-den/src/components/first-time-tips/FirstTimeTipsLayer.tsx", "placementOrder/opposite", "typed-record"),
		participant("lycaon-den/src/components/first-time-tips/FirstTimeTipsLayer.tsx", "placementOrder/perpendicular", "typed-record"),
		participant("lycaon/internal/browser/measure_relations.go", "edgeDistances", "map"),
		participant("scripts/portable-python-qual/py10/verify-pdf-render.py", "inspect_rendered_page/=edge_clip_pixels/dictionary", "dict"),
	), Reason: "Tooltip placement, geometric relations and PDF layout have independent coordinate systems."},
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

func copyIdentity(file, location, shape, domain string, members []string) string {
	return fmt.Sprintf("%s %q %q", participant(file, location, shape), domain, members)
}

func reviewedCount(key string, count int) string {
	if count == 1 {
		return key
	}
	return fmt.Sprintf("%s x%d", key, count)
}

func allLiteralSets(r *invariants.Run) []LiteralSet {
	return invariants.FamilyPart(r.Corpus, "vocab-sets literal collections", func() ([]LiteralSet, error) {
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

func (s LiteralSet) ownedOrNonSet(vocabs *invariants.VocabIndex) bool {
	return s.NonSet != "" || s.Declaration != "" || completeProjection(vocabs, s)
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
	vocabs := invariants.Vocabularies(r.Corpus)
	r.Expect(len(vocabs.All()), "declared vocabularies")
	sets := slices.Clone(allLiteralSets(r))
	checkCatalogTables(r, sets)
	reportIssues(r, checkPythonPolicyCodeValidations(r, vocabs, sets))
	r.Expect(len(sets), "extracted literal string sets")

	// Account for every occurrence, including branches that have identical
	// lexical roles. A changed multiplicity retires the old review.
	type match struct {
		key   string
		site  LiteralSet
		vocab *invariants.Vocabulary
	}
	var found []match
	counts := map[string]int{}
	for _, s := range sets {
		if s.ownedOrNonSet(vocabs) {
			continue
		}
		for _, v := range collectionDomains(vocabs, s) {
			if v.DeclaresSequence(s.File, s.Location) {
				continue
			}
			key := copyIdentity(s.File, s.Location, s.Shape, v.Name, s.Members)
			counts[key]++
			found = append(found, match{key, s, v})
		}
	}
	for _, m := range found {
		s, v := m.site, m.vocab
		r.ReportInput(s.site(reviewedCount(m.key, counts[m.key])), invariants.ID{Call: "check", Finding: "violation", Key: s.site(reviewedCount(m.key, counts[m.key])).Key}, "%s %s literal set [%s] duplicates declared vocabulary %s (%s) at %q",
			s.Lang, s.Shape, strings.Join(s.Members, ","), v.Name, v.Source, s.Location)
	}
}

func literalSetsDoNotDuplicateAcrossFiles(r *invariants.Run) {
	vocabs := invariants.Vocabularies(r.Corpus)
	sets := slices.Clone(allLiteralSets(r))
	checkCatalogTables(r, sets)
	checkPythonPolicyCodeValidations(r, vocabs, sets)
	verifySchemaConsumers(r, sets)
	verifyRequestFields(r, sets)
	workflowMirrors(r, sets)
	r.Expect(len(sets), "extracted literal string sets")

	reportIssues(r, detectionPairs(r, sets))

	byMembers := map[string][]LiteralSet{}
	members := map[string][]string{}
	for _, s := range sets {
		// Validated assignments are still sources for cross-file copies.
		if s.NonSet != "" || completeProjection(vocabs, s) || len(s.Members) < 3 || isOperatorTokenSet(s.Members) {
			continue
		}
		authoritative := false
		for _, v := range collectionDomains(vocabs, s) {
			if v.DeclaresSequence(s.File, s.Location) {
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
		locs := make([]string, 0, len(files))
		distinct := map[string]bool{}
		for _, st := range files {
			distinct[st.File] = true
			locs = append(locs, fmt.Sprintf("%s:%d %q %q", st.File, st.Line, st.Location, st.Shape))
		}
		sort.Strings(locs)
		r.ReportInput(files[0].site(duplicateIdentity(members[key], paths...)), invariants.ID{Call: "check", Finding: "violation", Key: files[0].site(duplicateIdentity(members[key], paths...)).Key}, "literal set [%s] is duplicated across %d files: %s",
			strings.Join(members[key], ","), len(distinct), strings.Join(locs, ", "))
	}
}
