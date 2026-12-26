package releasecontract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/policycode"
)

const retirementCatalogPath = "schemas/agent-public-retirements.json"

// retiredPolicyCodesPath is the one record of retired rejection codes; the
// agent-public record holds only the content contracts they may name.
var retiredPolicyCodesPath = "lycaon/config/" + config.RetiredPolicyCodes.String()

// catalogFormat is the format a candidate's catalog must use. Released catalogs
// keep the format they shipped with.
const catalogFormat = 2

// vocabularyKinds lists each format's vocabularies; format 2 adds theme keys
// and virtual roots and leaves rejection codes to the retired policy codes.
var vocabularyKinds = map[int][]string{
	1: {"host_facts", "rejection_codes", "tools", "workflow_terms", "anchors", "themes"},
	2: {"host_facts", "tools", "workflow_terms", "anchors", "themes", "theme_keys", "virtual_roots"},
}

// The required dotted namespace keeps a bare tool name from declaring a contract.
var contentContractID = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)

type vocabularyRetirements struct {
	FormatVersion         int                                        `json:"format_version"`
	PriorToolDispositions map[string]string                          `json:"prior_tool_dispositions,omitempty"`
	PriorToolEffects      map[string]string                          `json:"prior_tool_effects,omitempty"`
	ContentContracts      map[string]contentContract                 `json:"content_contracts"`
	Vocabularies          map[string]map[string]retirementSuccessors `json:"vocabularies"`
}

type contentContract struct {
	Version int    `json:"version"`
	Summary string `json:"summary"`
}

type contentContractRef struct {
	ContentContract string `json:"content_contract"`
	Version         int    `json:"version"`
}

// retirementSuccessors holds exactly one form: same-vocabulary names or a declared content contract.
type retirementSuccessors struct {
	Names    []string
	Contract *contentContractRef
}

func (s *retirementSuccessors) UnmarshalJSON(raw []byte) error {
	switch trimmed := bytes.TrimSpace(raw); {
	case bytes.HasPrefix(trimmed, []byte("[")):
		return decodeStrict(trimmed, &s.Names)
	case bytes.HasPrefix(trimmed, []byte("{")):
		s.Contract = &contentContractRef{}
		return decodeStrict(trimmed, s.Contract)
	}
	return fmt.Errorf("retirement successor must be a name list or a content contract object")
}

func decodeStrict(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("retirement catalog must contain one JSON document")
	}
	return nil
}

func parseRetirements(raw []byte) (vocabularyRetirements, error) {
	var retired vocabularyRetirements
	if err := decodeStrict(raw, &retired); err != nil {
		return retired, err
	}
	kinds, ok := vocabularyKinds[retired.FormatVersion]
	if !ok || len(retired.Vocabularies) != len(kinds) {
		return retired, fmt.Errorf("unsupported or incomplete agent-public retirement catalog")
	}
	for name, contract := range retired.ContentContracts {
		if !contentContractID.MatchString(name) {
			return retired, fmt.Errorf("content contract %q is not a namespaced identifier", name)
		}
		if contract.Version < 1 || strings.TrimSpace(contract.Summary) == "" {
			return retired, fmt.Errorf("content contract %s needs a positive version and a summary", name)
		}
	}
	for _, kind := range kinds {
		if retired.Vocabularies[kind] == nil {
			return retired, fmt.Errorf("missing retirement vocabulary %s", kind)
		}
		for name, successors := range retired.Vocabularies[kind] {
			if err := resolveContract(kind, name, successors.Contract, retired.ContentContracts); err != nil {
				return retired, err
			}
		}
	}
	if err := ValidatePriorToolDispositions(retired.PriorToolDispositions, func(name string) bool {
		_, ok := retired.Vocabularies["tools"][name]
		return ok
	}); err != nil {
		return retired, err
	}
	if err := ValidatePriorToolEffects(retired.PriorToolEffects, func(name string) bool {
		_, ok := retired.Vocabularies["tools"][name]
		return ok
	}); err != nil {
		return retired, err
	}
	return retired, nil
}

// ValidatePriorToolEffects checks prior_tool_effects, which states what a
// retired tool did to files, so a rule written for its name still applies.
func ValidatePriorToolEffects(prior map[string]string, isRetiredTool func(string) bool) error {
	for name, effect := range prior {
		if isRetiredTool == nil || !isRetiredTool(name) {
			return fmt.Errorf("prior_tool_effects names non-retired tool %q", name)
		}
		if effect != nativemanifest.RetiredEditsFiles && effect != nativemanifest.RetiredNoEffect {
			return fmt.Errorf("prior_tool_effects[%q] has unsupported effect %q", name, effect)
		}
	}
	return nil
}

// ValidatePriorToolDispositions is the single validation owner for the
// prior_tool_dispositions section of schemas/agent-public-retirements.json,
// shared by release checks and contract codegen.
func ValidatePriorToolDispositions(prior map[string]string, isRetiredTool func(string) bool) error {
	for name, disp := range prior {
		if isRetiredTool == nil || !isRetiredTool(name) {
			return fmt.Errorf("prior_tool_dispositions names non-retired tool %q", name)
		}
		if disp != "tool-and-command-form" {
			return fmt.Errorf("prior_tool_dispositions[%q] has unsupported disposition %q", name, disp)
		}
	}
	return nil
}

func resolveContract(kind, name string, ref *contentContractRef, contracts map[string]contentContract) error {
	if ref == nil {
		return nil
	}
	declared, ok := contracts[ref.ContentContract]
	if !ok {
		return fmt.Errorf("retired %s %s names undeclared content contract %q", kind, name, ref.ContentContract)
	}
	if ref.Version != declared.Version {
		return fmt.Errorf("retired %s %s names content contract %s version %d, declared %d", kind, name, ref.ContentContract, ref.Version, declared.Version)
	}
	return nil
}

// rejectionRetirements reads the rejection-code retirements a retired policy
// code catalog records. A row naming no successor keeps only its receipt
// lookup, as a retired approval outcome does.
func rejectionRetirements(raw []byte) (map[string]retirementSuccessors, error) {
	rows, err := policycode.ParseRetired(raw)
	if err != nil {
		return nil, err
	}
	out := make(map[string]retirementSuccessors, len(rows))
	for id, row := range rows {
		successors := retirementSuccessors{Names: row.Successors}
		if c := row.SuccessorContract; c != nil {
			successors.Contract = &contentContractRef{ContentContract: c.ContentContract, Version: c.Version}
		}
		if len(successors.Names) > 0 || successors.Contract != nil {
			out[id] = successors
		}
	}
	return out, nil
}

// recordedRejectionCodes returns the rejection-code retirements source
// records, or none when it has no retired policy code catalog.
func recordedRejectionCodes(source releaseSource) (map[string]retirementSuccessors, error) {
	paths, err := source.paths(path.Dir(retiredPolicyCodesPath))
	if err != nil || !slices.Contains(paths, retiredPolicyCodesPath) {
		return nil, err
	}
	raw, err := source.show(retiredPolicyCodesPath)
	if err != nil {
		return nil, err
	}
	return rejectionRetirements(raw)
}

// checkReleasedRetirements keeps every record a release published.
func checkReleasedRetirements(previous, current vocabularyRetirements) error {
	for kind, names := range previous.Vocabularies {
		for name, successors := range names {
			if !reflect.DeepEqual(current.Vocabularies[kind][name], successors) {
				return fmt.Errorf("released retirement %s %s was removed", kind, name)
			}
		}
	}
	for name, prior := range previous.ContentContracts {
		contract, ok := current.ContentContracts[name]
		if !ok {
			return fmt.Errorf("released content contract %s was removed", name)
		}
		if contract.Version < prior.Version {
			return fmt.Errorf("released content contract %s regressed to version %d", name, contract.Version)
		}
	}
	for name, priorDisp := range previous.PriorToolDispositions {
		if current.PriorToolDispositions[name] != priorDisp {
			return fmt.Errorf("released prior_tool_dispositions %s (%s) was removed or changed", name, priorDisp)
		}
	}
	for name, effect := range previous.PriorToolEffects {
		if current.PriorToolEffects[name] != effect {
			return fmt.Errorf("released prior_tool_effects %s (%s) was removed or changed", name, effect)
		}
	}
	return nil
}

// checkContractIdentities refuses a contract named after a tool, which would make it look callable.
func checkContractIdentities(contracts map[string]contentContract, before, after map[string]string, retired map[string]retirementSuccessors) error {
	for name := range contracts {
		_, released := before[name]
		_, active := after[name]
		_, retiring := retired[name]
		if released || active || retiring {
			return fmt.Errorf("content contract %s reuses a tool name", name)
		}
	}
	return nil
}
