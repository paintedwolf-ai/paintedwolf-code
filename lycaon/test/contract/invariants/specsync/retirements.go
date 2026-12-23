package specsync

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/releasecontract"
	"github.com/lycaon/lycaon/internal/releasecontract/releasecontracttest"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	retirementsSchemaPath  = "schemas/agent-public-retirements.json"
	generatedApprovalPath  = "lycaon/internal/settings/approval_tiers.generated.go"
	generatedContractsPath = "lycaon/internal/toolcontract/contracts.generated.go"
	generatedHTTPArgsPath  = "lycaon/internal/secretmatch/http_arguments.generated.go"
)

type generatedContractPaths struct {
	approvalGo            string
	contractsGo           string
	conditionKindsGo      string
	conditionKindsAPIGo   string
	conditionKindsOpenAPI string
	httpArgsGo            string
	retirements           string
}

func defaultGeneratedContractPaths(moduleRoot string) generatedContractPaths {
	repoRoot := filepath.Dir(moduleRoot)
	return generatedContractPaths{
		approvalGo:            filepath.Join(moduleRoot, "internal", "settings", "approval_tiers.generated.go"),
		contractsGo:           filepath.Join(moduleRoot, "internal", "toolcontract", "contracts.generated.go"),
		conditionKindsGo:      filepath.Join(moduleRoot, "internal", "watchkind", "kinds.generated.go"),
		conditionKindsAPIGo:   filepath.Join(moduleRoot, "pkg", "api", "watch_condition_kinds.generated.go"),
		conditionKindsOpenAPI: filepath.Join(repoRoot, "docs", "openapi", "components", "schemas", "watch-condition-kind.generated.yaml"),
		httpArgsGo:            filepath.Join(moduleRoot, "internal", "secretmatch", "http_arguments.generated.go"),
		retirements:           filepath.Join(repoRoot, "schemas", "agent-public-retirements.json"),
	}
}

// checkGeneratedNativeToolContracts runs the authoritative codegen-native-tool-contracts
// generator in --check mode against the provided output and retirements paths.
func checkGeneratedNativeToolContracts(ctx context.Context, moduleRoot string, paths generatedContractPaths) error {
	cmd := exec.CommandContext(ctx, "go", "run", "./cmd/codegen-native-tool-contracts",
		"--out-go", paths.approvalGo,
		"--out-contract-go", paths.contractsGo,
		"--out-condition-kinds-go", paths.conditionKindsGo,
		"--out-condition-kinds-api-go", paths.conditionKindsAPIGo,
		"--out-condition-kinds-openapi", paths.conditionKindsOpenAPI,
		"--out-http-arguments-go", paths.httpArgsGo,
		"--retirements", paths.retirements,
		"--check",
	)
	cmd.Dir = moduleRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("codegen-native-tool-contracts --check failed: %w\n%s", err, strings.TrimSpace(string(out)))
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
	},
	Check: func(r *invariants.Run) {
		moduleRoot := configlayout.FindModuleRoot()
		repoRoot := filepath.Dir(moduleRoot)

		retiredNames, err := releasecontracttest.RetiredToolNames(r.Bytes(retirementsSchemaPath))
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
	},
}}
