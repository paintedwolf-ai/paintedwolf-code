package releasecontract

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	noteContracts = `"content_contracts":{"paintedwolf.markdown_note":{"version":1,"summary":"Published Markdown."}},`
	noteSuccessor = `{"content_contract":"paintedwolf.markdown_note","version":1}`
	noteToolPath  = packsRoot + "/painted-wolf/platform/tools/schemas/retired_note.yaml"
)

func retirementCatalog(contracts, toolEntries string) []byte {
	return []byte(`{"format_version":2,` + contracts + `"vocabularies":{"host_facts":{},"tools":{` + toolEntries + `},"workflow_terms":{},"anchors":{},"themes":{},"theme_keys":{},"virtual_roots":{}}}`)
}

func contractRelease(catalog []byte, withNote bool) treeRelease {
	tree := publicVocabularyFixture()
	tree[capabilityPath] = []byte("host_facts: []\n")
	tree["schemas/guidance_registry.json"] = []byte(`{"hint_codes":{}}`)
	tree[retirementCatalogPath] = catalog
	if withNote {
		tree[noteToolPath] = []byte("schema: {}\n")
	}
	return tree
}

func TestRetiredToolResolvesToDeclaredContentContract(t *testing.T) {
	released := contractRelease(retirementCatalog("", ""), true)
	for _, tc := range []struct {
		name, contracts, entries, want string
		keepTool                       bool
		extraTool                      string
	}{
		{name: "AC-COMPAT-03 retired tool points to declared contract", contracts: noteContracts, entries: `"retired_note":` + noteSuccessor},
		{name: "AC-COMPAT-03 removal needs a successor", contracts: noteContracts, want: "without a named successor"},
		{name: "AC-COMPAT-03 unknown contract", contracts: noteContracts, entries: `"retired_note":{"content_contract":"paintedwolf.other_note","version":1}`, want: "undeclared content contract"},
		{name: "AC-COMPAT-03 wrong version", contracts: noteContracts, entries: `"retired_note":{"content_contract":"paintedwolf.markdown_note","version":2}`, want: "version 2, declared 1"},
		{name: "AC-COMPAT-03 missing version", contracts: noteContracts, entries: `"retired_note":{"content_contract":"paintedwolf.markdown_note"}`, want: "version 0, declared 1"},
		{name: "AC-COMPAT-03 empty object", contracts: noteContracts, entries: `"retired_note":{}`, want: "undeclared content contract"},
		{name: "AC-COMPAT-03 unknown field", contracts: noteContracts, entries: `"retired_note":{"content_contract":"paintedwolf.markdown_note","version":1,"alias":"x"}`, want: "unknown field"},
		{name: "AC-COMPAT-03 wait as undeclared contract", contracts: noteContracts, entries: `"retired_note":{"content_contract":"wait","version":1}`, want: "undeclared content contract"},
		{name: "AC-COMPAT-03 active tool as undeclared contract", contracts: noteContracts, entries: `"retired_note":{"content_contract":"read","version":1}`, want: "undeclared content contract"},
		{name: "AC-COMPAT-03 wait declared as contract", contracts: `"content_contracts":{"wait":{"version":1,"summary":"Not a contract."}},`, entries: `"retired_note":{"content_contract":"wait","version":1}`, want: "not a namespaced identifier"},
		{name: "AC-COMPAT-03 contract is not a string successor", contracts: noteContracts, entries: `"retired_note":["paintedwolf.markdown_note"]`, want: "unavailable successor"},
		{name: "AC-COMPAT-03 contract named after active tool", contracts: `"content_contracts":{"paintedwolf.tool":{"version":1,"summary":"Shadow."}},`, entries: `"retired_note":{"content_contract":"paintedwolf.tool","version":1}`, extraTool: "paintedwolf.tool", want: "reuses a tool name"},
		{name: "AC-COMPAT-03 contract named after released tool", contracts: `"content_contracts":{"retired.note":{"version":1,"summary":"Shadow."}},`, entries: `"retired_note":{"content_contract":"retired.note","version":1},"retired.note":["read"]`, want: "reuses a tool name"},
		{name: "AC-COMPAT-03 retired tool stays absent", contracts: noteContracts, entries: `"retired_note":` + noteSuccessor, keepTool: true, want: "was reused"},
		{name: "string successor in same vocabulary", entries: `"retired_note":["read"]`},
		{name: "string successor missing", entries: `"retired_note":["gone"]`, want: "unavailable successor"},
		{name: "empty string list", entries: `"retired_note":[]`, want: "no named successor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := contractRelease(retirementCatalog(tc.contracts, tc.entries), tc.keepTool)
			if tc.extraTool != "" {
				candidate[packsRoot+"/painted-wolf/platform/tools/schemas/"+tc.extraTool+".yaml"] = []byte("schema: {}\n")
			}
			err := checkAgentVocabulary(t.Context(), released, candidate)
			if tc.want == "" {
				testutil.FailErr(t, "check retirement", err)
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("check=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestReleasedContentContractRetirementIsPermanent(t *testing.T) {
	released := contractRelease(retirementCatalog(noteContracts, `"retired_note":`+noteSuccessor), false)
	for _, tc := range []struct {
		name, candidate, want string
	}{
		{name: "AC-COMPAT-03 unchanged", candidate: string(retirementCatalog(noteContracts, `"retired_note":`+noteSuccessor))},
		{name: "AC-COMPAT-03 retirement removed", candidate: string(retirementCatalog(noteContracts, "")), want: "released retirement"},
		{name: "AC-COMPAT-03 successor rewritten as a tool", candidate: string(retirementCatalog(noteContracts, `"retired_note":["read"]`)), want: "released retirement"},
		{name: "AC-COMPAT-03 contract removed", candidate: string(retirementCatalog("", "")), want: "released retirement"},
		{name: "AC-COMPAT-03 contract version advanced under a pinned retirement", candidate: string(retirementCatalog(`"content_contracts":{"paintedwolf.markdown_note":{"version":2,"summary":"Published Markdown."}},`, `"retired_note":`+noteSuccessor)), want: "version 1, declared 2"},
		{name: "AC-COMPAT-03 summary is display copy", candidate: string(retirementCatalog(`"content_contracts":{"paintedwolf.markdown_note":{"version":1,"summary":"Reworded."}},`, `"retired_note":`+noteSuccessor))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkAgentVocabulary(t.Context(), released, contractRelease([]byte(tc.candidate), false))
			if tc.want == "" {
				testutil.FailErr(t, "check released retirement", err)
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("check=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestReleasedRetirementFollowsItsRetiredSuccessors(t *testing.T) {
	t.Parallel()
	released := contractRelease(retirementCatalog("", `"old":["read","retired_note"]`), true)
	for _, tc := range []struct {
		name, entries, want string
	}{
		{name: "retired successor gives way to its own successor", entries: `"retired_note":["write"],"old":["read","write"]`},
		{name: "successor is listed once", entries: `"retired_note":["read"],"old":["read"]`},
		{name: "contract adds no name", entries: `"retired_note":` + noteSuccessor + `,"old":["read"]`},
		{name: "retired successor still named", entries: `"retired_note":["write"],"old":["read","retired_note"]`, want: "changed its successors"},
		{name: "live successor dropped", entries: `"retired_note":["write"],"old":["write"]`, want: "changed its successors"},
		{name: "unrelated successor added", entries: `"retired_note":["read"],"old":["read","write"]`, want: "changed its successors"},
		{name: "successors retired in a circle", entries: `"retired_note":["old"],"old":["retired_note"]`, want: "changed its successors"},
		{name: "record dropped", entries: `"retired_note":["read"]`, want: "was removed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			candidate := contractRelease(retirementCatalog(noteContracts, tc.entries), false)
			candidate[packsRoot+"/painted-wolf/platform/tools/schemas/write.yaml"] = []byte("schema: {}\n")
			err := checkAgentVocabulary(t.Context(), released, candidate)
			if tc.want == "" {
				testutil.FailErr(t, "check released retirement", err)
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("check=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestReleasedContentContractDeclarationIsPermanent(t *testing.T) {
	released, err := parseRetirements(retirementCatalog(`"content_contracts":{"paintedwolf.markdown_note":{"version":2,"summary":"Published Markdown."}},`, ""))
	testutil.FailErr(t, "parse released catalog", err)
	for _, tc := range []struct{ name, contracts, want string }{
		{name: "advanced", contracts: `"content_contracts":{"paintedwolf.markdown_note":{"version":3,"summary":"Published Markdown."}},`},
		{name: "removed", want: "was removed"},
		{name: "regressed", contracts: `"content_contracts":{"paintedwolf.markdown_note":{"version":1,"summary":"Published Markdown."}},`, want: "regressed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current, err := parseRetirements(retirementCatalog(tc.contracts, ""))
			testutil.FailErr(t, "parse candidate catalog", err)
			err = checkReleasedRetirements(released, current)
			if tc.want == "" {
				testutil.FailErr(t, "check released contract", err)
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("check=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestRetirementCatalogRefusesMalformedContentContracts(t *testing.T) {
	for name, raw := range map[string][]byte{
		"declaration unknown field":    retirementCatalog(`"content_contracts":{"paintedwolf.note":{"version":1,"summary":"Note.","callable":false}},`, ""),
		"declaration without summary":  retirementCatalog(`"content_contracts":{"paintedwolf.note":{"version":1}},`, ""),
		"declaration blank summary":    retirementCatalog(`"content_contracts":{"paintedwolf.note":{"version":1,"summary":" "}},`, ""),
		"declaration zero version":     retirementCatalog(`"content_contracts":{"paintedwolf.note":{"version":0,"summary":"Note."}},`, ""),
		"declaration string version":   retirementCatalog(`"content_contracts":{"paintedwolf.note":{"version":"1","summary":"Note."}},`, ""),
		"tool shaped declaration":      retirementCatalog(`"content_contracts":{"surface_note":{"version":1,"summary":"Note."}},`, ""),
		"mcp shaped declaration":       retirementCatalog(`"content_contracts":{"mcp_*":{"version":1,"summary":"Note."}},`, ""),
		"unknown vocabulary":           []byte(`{"format_version":2,"vocabularies":{"host_facts":{},"rejection_codes":{},"tools":{},"workflow_terms":{},"anchors":{},"palettes":{}}}`),
		"null successor":               retirementCatalog(noteContracts, `"old":null`),
		"scalar successor":             retirementCatalog(noteContracts, `"old":"read"`),
		"mixed successor list":         retirementCatalog(noteContracts, `"old":["read",`+noteSuccessor+`]`),
		"object list":                  retirementCatalog(noteContracts, `"old":[`+noteSuccessor+`]`),
		"contract and names":           retirementCatalog(noteContracts, `"old":{"content_contract":"paintedwolf.markdown_note","version":1,"names":["read"]}`),
		"contract in other vocabulary": []byte(`{"format_version":2,"vocabularies":{"host_facts":{"old":{"content_contract":"paintedwolf.other","version":1}},"tools":{},"workflow_terms":{},"anchors":{},"themes":{},"theme_keys":{},"virtual_roots":{}}}`),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseRetirements(raw); err == nil {
				t.Fatalf("malformed catalog passed: %s", raw)
			}
		})
	}
	parsed, err := parseRetirements(retirementCatalog(noteContracts, `"old":["read"],"older":`+noteSuccessor))
	testutil.FailErr(t, "parse both successor forms", err)
	tools := parsed.Vocabularies["tools"]
	if len(tools["old"].Names) != 1 || tools["old"].Contract != nil || tools["older"].Names != nil || tools["older"].Contract == nil {
		t.Fatalf("successor forms mixed: %+v", tools)
	}
}

func TestShippedRetirementCatalogDeclaresMarkdownNote(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(configlayout.FindModuleRoot(), "..", filepath.FromSlash(retirementCatalogPath)))
	testutil.FailErr(t, "read shipped catalog", err)
	catalog, err := parseRetirements(raw)
	testutil.FailErr(t, "parse shipped catalog", err)
	if contract := catalog.ContentContracts["paintedwolf.markdown_note"]; contract.Version != 1 {
		t.Fatalf("markdown note contract=%+v", contract)
	}
	if successors := catalog.Vocabularies["host_facts"]["paintedwolf.unparsed_json"]; len(successors.Names) != 2 || successors.Contract != nil {
		t.Fatalf("string successors changed form: %+v", successors)
	}
}

// AC-COMPAT-03: a name list passes the checker whenever its names exist, so only
// the shipped entries can show these names retire to the content contract.
func TestShippedRetirementsOfNoteNameTheContentContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(configlayout.FindModuleRoot(), "..", filepath.FromSlash(retirementCatalogPath)))
	testutil.FailErr(t, "read shipped catalog", err)
	catalog, err := parseRetirements(raw)
	testutil.FailErr(t, "parse shipped catalog", err)
	for _, tc := range []struct{ kind, name string }{
		{"tools", "surface_note"},
		{"host_facts", "paintedwolf.surface_note_offered"},
	} {
		got, ok := catalog.Vocabularies[tc.kind][tc.name]
		if !ok || len(got.Names) != 0 || got.Contract == nil || got.Contract.ContentContract != "paintedwolf.markdown_note" {
			t.Errorf("%s %s = %+v, want the markdown note contract", tc.kind, tc.name, got)
		}
	}
	retiredRaw, err := os.ReadFile(filepath.Join(configlayout.FindModuleRoot(), "..", filepath.FromSlash(retiredPolicyCodesPath)))
	testutil.FailErr(t, "read shipped retired policy codes", err)
	codes, err := rejectionRetirements(retiredRaw)
	testutil.FailErr(t, "parse shipped retired policy codes", err)
	if got := codes["SURFACE_NOTE_WORKER_SESSION"]; len(got.Names) != 0 || got.Contract == nil || got.Contract.ContentContract != "paintedwolf.markdown_note" {
		t.Errorf("rejection code SURFACE_NOTE_WORKER_SESSION = %+v, want the markdown note contract", got)
	}
	// The refusal a model sees reads the manifest; both must name the same tools.
	manifest, err := nativemanifest.Load()
	testutil.FailErr(t, "load native manifest", err)
	want := map[string]string{}
	for name, successors := range catalog.Vocabularies["tools"] {
		if successors.Contract != nil {
			want[name] = successors.Contract.ContentContract
		}
	}
	if !reflect.DeepEqual(manifest.RetiredToContentContract, want) {
		t.Fatalf("manifest %v, retirement catalog %v", manifest.RetiredToContentContract, want)
	}
}

// The receipt decoder and public content successors are independent. Retiring
// the last live reference must keep the original ID readable across upgrades.
func TestRetiredReceiptsPreserveEachReleasedCatalog(t *testing.T) {
	t.Parallel()
	const host = packsRoot + "/painted-wolf/platform/host/"
	const approvals = packsRoot + "/painted-wolf/security/host/approval-outcome-codes.yaml"
	const retired = host + "retired-policy-codes.yaml"
	const vocabulary = host + "policy-vocabulary.yaml"
	const policy = "categories:\n  worker_dispatch: {ui_visibility: benign}\nseverities:\n  info: {ui_visibility: benign}\nemit_channels:\n  banner: {ui_visibility: benign}\n"
	const outcomes = "approval_outcomes:\n  consent: {ui_visibility: normal, message: decision, scenarios: [{id: sample}]}\n"
	const entries = "retired_codes:\n  DISPATCH: {ui_visibility: normal}\n  GUARD: {ui_visibility: benign}\n"
	before := map[string]codeSignature{
		"DISPATCH": {Category: "worker_dispatch", Severity: "info", Emit: "banner"},
		"GUARD":    {Category: "recoverable", Emit: "guard:file"},
	}
	legacy := treeRelease{approvals: []byte("approval_outcomes:\n  consent: {}\n")}
	candidate := treeRelease{retired: []byte(entries), approvals: []byte(outcomes), vocabulary: []byte(policy)}
	testutil.FailErr(t, "retain pre-catalog visibility", checkPolicyReceipts(t.Context(), legacy, candidate, before, nil))
	for name, broken := range map[string]treeRelease{
		"invalid approval":      {retired: []byte(entries), approvals: []byte(strings.Replace(outcomes, "normal", "other", 1))},
		"missing stock":         {approvals: []byte(outcomes)},
		"missing approval":      {retired: []byte(entries)},
		"dispatch suppressed":   {approvals: []byte(outcomes), retired: []byte(strings.Replace(entries, "normal", "benign", 1))},
		"guard made noisy":      {approvals: []byte(outcomes), retired: []byte(strings.Replace(entries, "benign", "normal", 1))},
		"approval also retired": {approvals: []byte(outcomes), retired: []byte(entries + "  consent: {ui_visibility: normal}\n")},
	} {
		if err := checkPolicyReceipts(t.Context(), legacy, broken, before, nil); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	if err := checkPolicyReceipts(t.Context(), candidate, treeRelease{approvals: []byte(outcomes)}, nil, nil); err == nil {
		t.Fatal("a later release dropped previously retired codes")
	}
	// A frozen policy vocabulary takes precedence over the earlier Go rules.
	declared := treeRelease{vocabulary: []byte(policy)}
	live := map[string]codeSignature{"DISPATCH": before["DISPATCH"]}
	if err := checkPolicyReceipts(t.Context(), declared, candidate, live, nil); err == nil {
		t.Fatal("ignored the released vocabulary in favor of pre-catalog semantics")
	}
	candidate[retired] = []byte(strings.Replace(entries, "normal", "benign", 1))
	testutil.FailErr(t, "honor the released vocabulary", checkPolicyReceipts(t.Context(), declared, candidate, live, nil))
	retiredOnly := treeRelease{retired: []byte("retired_codes:\n  DISPATCH: {ui_visibility: benign}\n")}
	if err := checkPolicyReceipts(t.Context(), retiredOnly, declared, nil, live); err == nil {
		t.Fatal("a previously retired code became live")
	}
}

// A matching spelling and visibility do not authorize moving an ID between
// approval and policy producers. Either can retire into lookup-only history.
func TestPolicyReceiptProducerIdentitySurvivesRetirement(t *testing.T) {
	t.Parallel()
	const approvals = packsRoot + "/painted-wolf/security/host/approval-outcome-codes.yaml"
	const host = packsRoot + "/painted-wolf/platform/host/"
	const registry = "schemas/guidance_registry.json"
	const catalog = "approval_outcomes:\n  consent: {ui_visibility: normal, message: decision, scenarios: [{id: sample}]}\n"
	approval := contractRelease(retirementCatalog("", ""), false)
	approval[approvals] = []byte(catalog)
	policy := contractRelease(retirementCatalog("", ""), false)
	policy[registry] = []byte(`{"hint_codes":{"consent":{"category":"blocked","emit":"rule","severity":"error"}}}`)
	policy[host+"policy-vocabulary.yaml"] = []byte("categories:\n  blocked: {ui_visibility: normal}\nseverities:\n  error: {ui_visibility: normal}\nemit_channels:\n  rule: {ui_visibility: normal}\n")
	lookup := contractRelease(retirementCatalog("", ""), false)
	lookup[host+"retired-policy-codes.yaml"] = []byte("retired_codes:\n  consent: {ui_visibility: normal}\n")
	testutil.FailErr(t, "unchanged policy", checkAgentVocabulary(t.Context(), policy, policy))
	testutil.FailErr(t, "unchanged approval", checkAgentVocabulary(t.Context(), approval, approval))
	testutil.FailErr(t, "approval to historical receipt", checkAgentVocabulary(t.Context(), approval, lookup))
	testutil.FailErr(t, "retired receipt survives later release", checkAgentVocabulary(t.Context(), lookup, lookup))
	if checkAgentVocabulary(t.Context(), lookup, approval) == nil || checkAgentVocabulary(t.Context(), approval, policy) == nil {
		t.Fatal("same spelling and visibility allowed a different producer")
	}
	// Retiring policy guidance to content does not grant an approval identity.
	next := retirementCatalog(noteContracts, "")
	lookup[retirementCatalogPath], approval[retirementCatalogPath] = next, next
	lookup[host+"retired-policy-codes.yaml"] = []byte("retired_codes:\n  consent: {ui_visibility: normal, successor_contract: {content_contract: paintedwolf.markdown_note, version: 1}}\n")
	testutil.FailErr(t, "policy to historical receipt", checkAgentVocabulary(t.Context(), policy, lookup))
	if checkAgentVocabulary(t.Context(), policy, approval) == nil {
		t.Fatal("retired guidance silently became an approval outcome")
	}
}
