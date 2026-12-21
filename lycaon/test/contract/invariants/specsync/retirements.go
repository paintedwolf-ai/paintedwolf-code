package specsync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	retirementsSchemaPath  = "schemas/agent-public-retirements.json"
	releasedBaselinesPath  = "lycaon/internal/db/released-baselines.json"
	generatedContractsPath = "lycaon/internal/toolcontract/contracts.generated.go"
)

type retirementEntry struct {
	Successors      []string
	ContentContract string
}

func (e *retirementEntry) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	switch {
	case bytes.HasPrefix(trimmed, []byte("[")):
		return json.Unmarshal(trimmed, &e.Successors)
	case bytes.HasPrefix(trimmed, []byte("{")):
		var obj struct {
			ContentContract string `json:"content_contract"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return err
		}
		e.ContentContract = obj.ContentContract
		return nil
	default:
		return fmt.Errorf("retirement entry must be a successor list or content_contract object")
	}
}

func checkRetirementsAndContractsDrift(retirementsJSON []byte, compiled map[string]toolcontract.Retirement, cfg nativemanifest.Config, releasedBaselinesJSON []byte) []string {
	var violations []string
	var doc struct {
		Vocabularies struct {
			Tools map[string]retirementEntry `json:"tools"`
		} `json:"vocabularies"`
	}
	if err := json.Unmarshal(retirementsJSON, &doc); err != nil {
		return []string{fmt.Sprintf("decode %s: %v", retirementsSchemaPath, err)}
	}
	if len(doc.Vocabularies.Tools) == 0 {
		violations = append(violations, fmt.Sprintf("%s defines zero retired tools", retirementsSchemaPath))
	}

	schemaNames := make([]string, 0, len(doc.Vocabularies.Tools))
	for name := range doc.Vocabularies.Tools {
		schemaNames = append(schemaNames, name)
	}
	sort.Strings(schemaNames)

	for _, name := range schemaNames {
		want := doc.Vocabularies.Tools[name]
		if len(want.Successors) == 0 && want.ContentContract == "" {
			violations = append(violations, fmt.Sprintf("%s: retired tool %q has neither successors nor content_contract", retirementsSchemaPath, name))
			continue
		}
		got, ok := compiled[name]
		if !ok {
			violations = append(violations, fmt.Sprintf("%s: retired tool %q missing from compiled %s", retirementsSchemaPath, name, generatedContractsPath))
			continue
		}
		if !slices.Equal(got.Successors, want.Successors) || got.ContentContract != want.ContentContract {
			violations = append(violations, fmt.Sprintf("%s: retired tool %q drifted (compiled=%+v, schema=%+v)", generatedContractsPath, name, got, want))
		}
	}

	compiledNames := make([]string, 0, len(compiled))
	for name := range compiled {
		compiledNames = append(compiledNames, name)
	}
	sort.Strings(compiledNames)
	for _, name := range compiledNames {
		if _, ok := doc.Vocabularies.Tools[name]; !ok {
			violations = append(violations, fmt.Sprintf("%s: compiled retired tool %q absent from %s", generatedContractsPath, name, retirementsSchemaPath))
		}
	}

	if err := cfg.ValidateToolContracts(); err != nil {
		violations = append(violations, fmt.Sprintf("nativemanifest.ValidateToolContracts: %v", err))
	}
	for name := range cfg.ToolContracts {
		if _, ok := toolcontract.Lookup(name); !ok {
			violations = append(violations, fmt.Sprintf("%s: live manifest tool %q missing from compiled toolcontract.Lookup", generatedContractsPath, name))
		}
	}

	var baselines map[string]any
	if err := json.Unmarshal(releasedBaselinesJSON, &baselines); err != nil {
		violations = append(violations, fmt.Sprintf("decode %s: %v", releasedBaselinesPath, err))
	}
	return violations
}

var retirementRules = []invariants.Invariant{{
	// W3/W5: schemas/agent-public-retirements.json, compiled toolcontract retirements,
	// live nativemanifest tool contracts, and released-baselines metadata stay in step.
	Name: "retired-tools-and-generated-contracts-fresh",
	Anchors: []invariants.Anchor{
		invariants.File(retirementsSchemaPath),
		invariants.File(releasedBaselinesPath),
		invariants.File(generatedContractsPath),
		invariants.Func("internal/toolcontract", "RetiredNames"),
		invariants.Func("internal/nativemanifest", "Load"),
	},
	Check: func(r *invariants.Run) {
		retirementsJSON := r.Bytes(retirementsSchemaPath)
		releasedBaselinesJSON := r.Bytes(releasedBaselinesPath)
		cfg, err := nativemanifest.Load()
		must(r, "load nativemanifest", err)

		compiled := make(map[string]toolcontract.Retirement)
		for _, name := range toolcontract.RetiredNames() {
			if ret, ok := toolcontract.Retired(name); ok {
				compiled[name] = ret
			}
		}
		r.Expect("compiled retired tool set is non-empty", len(compiled) > 0)
		r.Expect("live native manifest tool contracts are non-empty", len(cfg.ToolContracts) > 0)

		reportAll(r, checkRetirementsAndContractsDrift(retirementsJSON, compiled, cfg, releasedBaselinesJSON))
	},
}}
