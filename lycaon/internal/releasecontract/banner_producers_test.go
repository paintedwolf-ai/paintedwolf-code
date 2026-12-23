package releasecontract

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/pkg/api"
)

const guidanceRegistry = "schemas/guidance_registry.json"

func fixtureRegistry(t *testing.T, codes map[string]string) []byte {
	t.Helper()
	entries := map[string]codeSignature{}
	for name, emit := range codes {
		entries[name] = codeSignature{Emit: emit, Severity: "info"}
	}
	raw, err := json.Marshal(map[string]any{"hint_codes": entries})
	testutil.FailErr(t, "encode public registry", err)
	return raw
}

func TestStableHintProducerAndSuccessorChanges(t *testing.T) {
	repo := t.TempDir()
	files := stableCheckTree(t)
	const producer = "lycaon/internal/document/results.go"
	const shipped = `package document
 import hints "github.com/lycaon/lycaon/internal/guidance"
 func render(body string,extra bool)string{
  code:="SOURCE_FINISHED"
  if extra{code="SOURCE_EXTENDED"}
  return hints.AppendOutputBanner(body,code,"")
 }`
	const surviving = `package document
 import hints "github.com/lycaon/lycaon/internal/guidance"
 func render(body string)string{return hints.AppendOutputBanner(body,"SOURCE_FINISHED","")}`
	const contract = `"content_contracts":{"document.observed":{"version":3,"summary":"The source was observed."}},`
	const migration = "  SOURCE_EXTENDED: {ui_visibility: benign, successor_contract: {content_contract: document.observed, version: 3}}\n"
	public := map[string]string{"SOURCE_FINISHED": "banner", "SOURCE_EXTENDED": "banner", "TRACKER_EMPTY": "guard:tracker"}
	files[producer] = []byte(shipped)
	files[guidanceRegistry] = fixtureRegistry(t, public)
	writeReleaseTree(t, repo, files)
	gittest.InitCommit(t, repo, "published observation codes")
	gittest.Run(t, repo, "tag", "v1.0.1")
	check := func(t *testing.T, body string, codes map[string]string, contracts, entries, want string) {
		t.Helper()
		retiredYAML := "retired_codes: {}\n"
		if entries != "" {
			retiredYAML = "retired_codes:\n" + entries
		}
		writeReleaseTree(t, repo, treeRelease{
			producer:               []byte(body),
			guidanceRegistry:       fixtureRegistry(t, codes),
			retirementCatalogPath:  retirementCatalog(contracts, ""),
			retiredPolicyCodesPath: []byte(retiredYAML),
		})
		err := CheckCompatibility(t.Context(), repo, "", io.Discard)
		if want == "" {
			testutil.FailErr(t, "release compatibility", err)
			return
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("release compatibility = %v, expected failure identifying %q", err, want)
		}
	}
	check(t, shipped, public, "", "", "")
	newCode := maps.Clone(public)
	newCode["UNPUBLISHED_EVENT"] = "banner"
	check(t, shipped, newCode, "", "", "UNPUBLISHED_EVENT")
	check(t, surviving, public, "", "", "SOURCE_EXTENDED")
	check(t, "package document", public, "", "", "SOURCE_EXTENDED, SOURCE_FINISHED")
	check(t, "package document\nfunc bad(", public, "", "", "parse hint producer")
	after := map[string]string{"SOURCE_FINISHED": "banner", "TRACKER_EMPTY": "guard:tracker"}
	check(t, surviving, after, "", "", "SOURCE_EXTENDED was removed")
	check(t, surviving, after, "", migration, "undeclared content contract")
	check(t, surviving, after, contract, strings.Replace(migration, "3", "2", 1), "version 2, declared 3")
	check(t, surviving, after, "", "  SOURCE_EXTENDED: {ui_visibility: benign, successors: [MISSING]}\n", "unavailable successor")
	check(t, surviving, after, "", "  SOURCE_EXTENDED: {ui_visibility: benign, successors: [SOURCE_FINISHED]}\n", "")
	check(t, surviving, after, contract, migration, "")
	writeReleaseTree(t, repo, treeRelease{"VERSION": []byte("1.0.2\n")})
	gittest.CommitAll(t, repo, "publish content contract")
	gittest.Run(t, repo, "tag", "v1.0.2")
	check(t, surviving, after, contract, migration, "")
	check(t, surviving, after, contract, "", "released retirement")
	check(t, shipped, public, contract, migration, "was reused")
}

func TestStableHintRemovalAcrossChannels(t *testing.T) {
	repo := t.TempDir()
	files := stableCheckTree(t)
	channels := map[string]string{"GUARD": "guard:dispatch", "RULE": "rule:author", "PROMPT": "inject:phase", "UI": "ui:status", "IMPLICIT": ""}
	files[guidanceRegistry] = fixtureRegistry(t, channels)
	writeReleaseTree(t, repo, files)
	gittest.InitCommit(t, repo, "published channels")
	gittest.Run(t, repo, "tag", "v1.0.1")
	for code, channel := range channels {
		candidate := maps.Clone(channels)
		delete(candidate, code)
		writeReleaseTree(t, repo, treeRelease{guidanceRegistry: fixtureRegistry(t, candidate)})
		if err := CheckCompatibility(t.Context(), repo, "", io.Discard); err == nil || !strings.Contains(err.Error(), code+" was removed") {
			t.Fatalf("removing %s from channel %q: %v", code, channel, err)
		}
	}
}

// Check the entire released hint vocabulary without broadening unrelated
// extension and migration comparisons to earlier releases.
func TestStableTagsPreservePublicHints(t *testing.T) {
	repo := filepath.Dir(configlayout.FindModuleRoot())
	source := gitRelease{ctx: t.Context(), repoRoot: repo}
	versions, err := mergedReleaseVersions(source)
	testutil.FailErr(t, "enumerate merged releases", err)
	current, err := codeVocabulary(diskRelease{root: repo})
	testutil.FailErr(t, "read candidate hints", err)
	retired, err := recordedRejectionCodes(diskRelease{root: repo})
	testutil.FailErr(t, "read retired policy codes", err)
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load active guidance", err)
	count := 0
	for _, version := range versions {
		if version.Prerelease() != "" {
			continue
		}
		source.tag = "v" + version.String()
		old, err := codeVocabulary(source)
		testutil.FailErr(t, "read released hints for "+source.tag, err)
		if len(old) == 0 {
			t.Fatalf("empty released vocabulary at %s", source.tag)
		}
		err = checkVocabulary("rejection code", old, current, retired, nil)
		testutil.FailErr(t, "compare public hints for "+source.tag, err)
		for code, signature := range old {
			if _, retiredCode := retired[code]; retiredCode && strings.HasPrefix(signature.Emit, "guard:") {
				t.Run(source.tag+"/"+code, func(t *testing.T) {
					checkReplayedGuard(t, hints, code, signature.Emit)
				})
			}
		}
		count++
	}
	if count == 0 {
		t.Fatal("no stable release supplied a hint vocabulary")
	}
}

type missingProducer struct{ treeRelease }

func (r missingProducer) show(path string) ([]byte, error) {
	if path == "lycaon/internal/tracker/emit.go" {
		return nil, os.ErrNotExist
	}
	return r.treeRelease.show(path)
}

func TestBannerProducerReadFailureIsNotAnEmptyInventory(t *testing.T) {
	tree := missingProducer{treeRelease{"lycaon/internal/tracker/emit.go": nil}}
	err := checkHintProducers(tree, map[string]codeSignature{"TRACKER_ENDED": {Emit: "banner"}})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("producer read failure = %v", err)
	}
}

// Reconstruct a stored guard refusal from the released registry. A completed
// banner is a different outcome, even when it shares the same vocabulary.
func checkReplayedGuard(t *testing.T, hints *guidance.HintConfig, code, emit string) {
	t.Helper()
	if _, active := hints.HintCodes[code]; active {
		t.Fatalf("retired guard %s has a live policy", code)
	}
	content := "Code: " + code + "\nRecorded refusal"
	details := map[string]any{"origin": emit, "reason": "recorded refusal"}
	wire, err := json.Marshal(map[string]any{
		"content": content, "outcome": "rejected", "codes": []string{code},
		"feedback": []map[string]any{{"code": code, "details": details}}, "ui_visibility": "benign",
	})
	testutil.FailErr(t, "encode historical refusal", err)
	var saved api.ToolResult
	testutil.FailErr(t, "decode historical refusal", json.Unmarshal(wire, &saved))
	if saved.Outcome != api.ToolResultOutcomeRejected || saved.Content != content || saved.UiVisibility != api.ToolResultUiVisibilityBenign ||
		len(saved.Codes) != 1 || saved.PrimaryCode() != code || len(saved.Feedback) != 1 || saved.Feedback[0].Code != code || !reflect.DeepEqual(saved.Feedback[0].Details, details) {
		t.Fatalf("lost saved refusal: %+v", saved)
	}
	var typedCodes []policycode.Code
	for _, raw := range saved.Codes {
		c, ok := policycode.Resolve(raw)
		if !ok {
			t.Fatalf("saved refusal code %q failed to resolve", raw)
		}
		typedCodes = append(typedCodes, c)
	}
	facts := guidance.ToolResultFacts{Codes: typedCodes, Feedback: saved.Feedback, Outcome: saved.Outcome}
	replayed := guidance.ComposeToolResult(saved.Content, facts)
	if !reflect.DeepEqual(replayed, &saved) {
		t.Fatalf("replay changed refusal: %+v, saved %+v", replayed, saved)
	}
	bodyOnly := guidance.ComposeToolResult(content, guidance.ToolResultFacts{})
	if bodyOnly == nil || bodyOnly.Content != content || bodyOnly.Outcome != api.ToolResultOutcomeCompleted ||
		bodyOnly.UiVisibility != api.ToolResultUiVisibilityNormal || len(bodyOnly.Codes) != 0 || len(bodyOnly.Feedback) != 0 {
		t.Fatalf("body-only copy promoted to refusal: %+v", bodyOnly)
	}
}
