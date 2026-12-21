package specsync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/releasecontract"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	retirementsSchemaPath     = "schemas/agent-public-retirements.json"
	dispositionsCatalogPath   = "lycaon/config/packs/painted-wolf/platform/tools/command-language-v1/dispositions.json"
	generatedApprovalPath     = "lycaon/internal/settings/approval_tiers.generated.go"
	generatedContractsPath    = "lycaon/internal/toolcontract/contracts.generated.go"
	generatedHTTPArgsPath     = "lycaon/internal/secretmatch/http_arguments.generated.go"
)

type generatedContractPaths struct {
	approvalGo  string
	contractsGo string
	httpArgsGo  string
	retirements string
}

func defaultGeneratedContractPaths(moduleRoot string) generatedContractPaths {
	repoRoot := filepath.Dir(moduleRoot)
	return generatedContractPaths{
		approvalGo:  filepath.Join(moduleRoot, "internal", "settings", "approval_tiers.generated.go"),
		contractsGo: filepath.Join(moduleRoot, "internal", "toolcontract", "contracts.generated.go"),
		httpArgsGo:  filepath.Join(moduleRoot, "internal", "secretmatch", "http_arguments.generated.go"),
		retirements: filepath.Join(repoRoot, "schemas", "agent-public-retirements.json"),
	}
}

// checkGeneratedNativeToolContracts runs the authoritative codegen-native-tool-contracts
// generator in --check mode against the provided output and retirements paths.
func checkGeneratedNativeToolContracts(ctx context.Context, moduleRoot string, paths generatedContractPaths) error {
	cmd := exec.CommandContext(ctx, "go", "run", "./cmd/codegen-native-tool-contracts",
		"--out-go", paths.approvalGo,
		"--out-contract-go", paths.contractsGo,
		"--out-http-arguments-go", paths.httpArgsGo,
		"--retirements", paths.retirements,
		"--check",
	)
	cmd.Dir = moduleRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("codegen-native-tool-contracts --check failed: %v\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

var retirementRules = []invariants.Invariant{{
	// W3/W5: generated native tool contracts match authoritative generation
	// (including live contract fields and retirements) and released public
	// vocabularies remain compatible with the newest merged release baseline.
	Name: "retired-tools-and-generated-contracts-fresh",
	Anchors: []invariants.Anchor{
		invariants.File(retirementsSchemaPath),
		invariants.File(generatedApprovalPath),
		invariants.File(generatedContractsPath),
		invariants.File(generatedHTTPArgsPath),
		invariants.Func("internal/releasecontract", "CheckCompatibility"),
		invariants.Func("internal/releasecontract", "RetiredToolNames"),
	},
	Check: func(r *invariants.Run) {
		moduleRoot := configlayout.FindModuleRoot()
		repoRoot := filepath.Dir(moduleRoot)

		retiredNames, err := releasecontract.RetiredToolNames(r.Bytes(retirementsSchemaPath))
		must(r, "parse retired tool names", err)
		r.Expect(len(retiredNames), "authoritative retired tool entries")

		if err := checkGeneratedNativeToolContracts(context.Background(), moduleRoot, defaultGeneratedContractPaths(moduleRoot)); err != nil {
			r.Report("%v", err)
		}

		gittestsetup.Enable()
		var compatOut bytes.Buffer
		if err := releasecontract.CheckCompatibility(context.Background(), repoRoot, "", &compatOut); err != nil {
			// Shallow test clones without release tags cannot run git-tag baseline diff;
			// full clones and CI must pass release compatibility cleanly.
			if !strings.Contains(err.Error(), "release history is shallow") && !strings.Contains(err.Error(), "no stable post-v1 release baseline") {
				r.Report("releasecontract.CheckCompatibility: %v", err)
			}
		}

		verifyHistoricalCommandFormTools(r, repoRoot, retiredNames)
	},
}}

// verifyHistoricalCommandFormTools verifies toolcontract.HistoricalCommandFormTools()
// against the actual git history of dispositions.json (retired entries whose prior
// disposition was tool-and-command-form) so historical command provenance neither
// drifts nor broadens trust to non-command-backed RetiredToCommand tools.
func verifyHistoricalCommandFormTools(r *invariants.Run, repoRoot string, retiredNames []string) {
	retiredSet := make(map[string]bool, len(retiredNames))
	for _, name := range retiredNames {
		retiredSet[name] = true
	}
	actual := toolcontract.HistoricalCommandFormTools()
	for _, name := range actual {
		if !retiredSet[name] || !toolcontract.RetiredToCommand(name) || toolcontract.CommandFormTool(name) || toolcontract.IsCommandOperation(name) {
			r.Report("historical command-form tool %q violates retired tool-and-command-form bounds", name)
		}
	}

	shallowOut, err := exec.Command("git", "-C", repoRoot, "rev-parse", "--is-shallow-repository").Output()
	if err != nil || strings.TrimSpace(string(shallowOut)) == "true" {
		return
	}
	logOut, err := exec.Command("git", "-C", repoRoot, "log", "--format=%H", "--", dispositionsCatalogPath).Output()
	if err != nil {
		return
	}
	historicalSet := map[string]bool{}
	var parseDoc = func(raw []byte) {
		var doc struct {
			Tools []struct {
				Tool        string `json:"tool"`
				Disposition string `json:"disposition"`
			} `json:"tools"`
		}
		if json.Unmarshal(raw, &doc) != nil {
			return
		}
		for _, entry := range doc.Tools {
			if entry.Disposition == toolcontract.DispositionToolAndCommandForm &&
				retiredSet[entry.Tool] &&
				!toolcontract.CommandFormTool(entry.Tool) &&
				!toolcontract.IsCommandOperation(entry.Tool) {
				historicalSet[entry.Tool] = true
			}
		}
	}
	for _, commit := range strings.Fields(string(logOut)) {
		raw, err := exec.Command("git", "-C", repoRoot, "show", commit+":"+dispositionsCatalogPath).Output()
		if err == nil {
			parseDoc(raw)
		}
	}
	if len(historicalSet) == 0 {
		return
	}
	expected := make([]string, 0, len(historicalSet))
	for name := range historicalSet {
		expected = append(expected, name)
	}
	slices.Sort(expected)
	r.Diff("historical command-form tools vs dispositions.json history", expected, actual)
}
