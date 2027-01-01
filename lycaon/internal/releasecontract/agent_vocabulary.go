package releasecontract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/policycode"
	"gopkg.in/yaml.v3"
)

const capabilityPath = packsRoot + "/painted-wolf/platform/host/anchors/oar-profile.yaml"

type factSignature struct {
	Name        string `yaml:"name"`
	Type        string `yaml:"type"`
	Observation string `yaml:"observation"`
}

// keepsReleasedFact allows a description where the release had none.
func keepsReleasedFact(released, current factSignature) bool {
	if released.Observation == "" {
		released.Observation = current.Observation
	}
	return released == current
}

// keepsReleasedCode leaves out the place that raised the code: only the emit
// channel, the category and the severity decide how a result is shown.
func keepsReleasedCode(released, current codeSignature) bool {
	return released.Category == current.Category && released.Severity == current.Severity &&
		released.metadata().EmitChannel() == current.metadata().EmitChannel()
}

func sameSignature[T any](released, current T) bool { return reflect.DeepEqual(released, current) }

type factDeclaration struct {
	Name              string `yaml:"name"`
	Type              string `yaml:"type"`
	Observation       string `yaml:"observation"`
	Diagnostic        bool   `yaml:"diagnostic"`
	CompatibilityOnly bool   `yaml:"compatibility_only"`
	ReviewDetail      string `yaml:"review_detail"`
	ToolProperty      string `yaml:"tool_property"`
}

func (d factDeclaration) signature() factSignature {
	return factSignature{
		Name:        d.Name,
		Type:        d.Type,
		Observation: d.Observation,
	}
}

type codeSignature struct {
	Category string `json:"category"`
	Emit     string `json:"emit"`
	Severity string `json:"severity"`
}

func (s codeSignature) metadata() policycode.Metadata {
	return policycode.Metadata{Category: s.Category, Severity: s.Severity, Emit: s.Emit}
}

func checkAgentVocabulary(ctx context.Context, release releaseSource, current releaseSource) error {
	raw, err := current.show(retirementCatalogPath)
	if err != nil {
		return err
	}
	retired, err := parseRetirements(raw)
	if err != nil {
		return err
	}
	if retired.FormatVersion != catalogFormat {
		return fmt.Errorf("%s must use format %d", retirementCatalogPath, catalogFormat)
	}
	paths, err := release.paths("schemas")
	if err != nil {
		return err
	}
	for _, rel := range paths {
		if rel != retirementCatalogPath {
			continue
		}
		raw, err := release.show(rel)
		if err != nil {
			return err
		}
		previous, err := parseRetirements(raw)
		if err != nil {
			return err
		}
		if err := checkReleasedRetirements(previous, retired); err != nil {
			return err
		}
	}
	before, err := factVocabulary(release)
	if err != nil {
		return err
	}
	afterDecls, err := factDeclarations(current)
	if err != nil {
		return err
	}
	after := make(map[string]factSignature, len(afterDecls))
	for name, decl := range afterDecls {
		after[name] = decl.signature()
	}
	differences := []error{
		checkVocabulary("host fact", before, after, retired.Vocabularies["host_facts"], keepsReleasedFact, oarcopy.IsPortableFact),
		checkCompatibilityOnlyFacts(before, afterDecls),
	}
	oldCodes, err := codeVocabulary(release)
	if err != nil {
		return err
	}
	newCodes, err := codeVocabulary(current)
	if err != nil {
		return err
	}
	retiredCodes, err := recordedRejectionCodes(current)
	if err != nil {
		return err
	}
	for id, successors := range retiredCodes {
		if err := resolveContract("rejection code", id, successors.Contract, retired.ContentContracts); err != nil {
			return err
		}
	}
	releasedCodes, err := recordedRejectionCodes(release)
	if err != nil {
		return err
	}
	for id, successors := range releasedCodes {
		if !reflect.DeepEqual(retiredCodes[id], successors) {
			return fmt.Errorf("released retirement rejection code %s was removed", id)
		}
	}
	differences = append(differences,
		checkVocabulary("rejection code", oldCodes, newCodes, retiredCodes, keepsReleasedCode, nil),
		checkPolicyReceipts(ctx, release, current, oldCodes, newCodes))
	beforePublic, err := publicVocabularies(release)
	if err != nil {
		return err
	}
	afterPublic, err := publicVocabularies(current)
	if err != nil {
		return err
	}
	differences = append(differences, checkContractIdentities(retired.ContentContracts, beforePublic["tools"], afterPublic["tools"], retired.Vocabularies["tools"]))
	kinds := maps.Clone(beforePublic)
	maps.Copy(kinds, afterPublic)
	for _, kind := range slices.Sorted(maps.Keys(kinds)) {
		differences = append(differences, checkVocabulary(kind, beforePublic[kind], afterPublic[kind], retired.Vocabularies[kind], sameSignature, nil))
	}
	return errors.Join(differences...)
}

func factVocabulary(source releaseSource) (map[string]factSignature, error) {
	decls, err := factDeclarations(source)
	if err != nil {
		return nil, err
	}
	result := make(map[string]factSignature, len(decls))
	for name, decl := range decls {
		result[name] = decl.signature()
	}
	return result, nil
}

func factDeclarations(source releaseSource) (map[string]factDeclaration, error) {
	raw, err := source.show(capabilityPath)
	if err != nil {
		return nil, err
	}
	var document struct {
		Facts []factDeclaration `yaml:"host_facts"`
	}
	if err := yaml.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	result := map[string]factDeclaration{}
	for _, fact := range document.Facts {
		if _, ok := result[fact.Name]; ok {
			return nil, fmt.Errorf("duplicate host fact %s", fact.Name)
		}
		result[fact.Name] = fact
	}
	return result, nil
}

func checkCompatibilityOnlyFacts(before map[string]factSignature, current map[string]factDeclaration) error {
	var differences []error
	for _, name := range slices.Sorted(maps.Keys(current)) {
		decl := current[name]
		if !decl.CompatibilityOnly {
			continue
		}
		if !decl.Diagnostic || decl.ReviewDetail != "" || decl.ToolProperty != "" {
			differences = append(differences, fmt.Errorf("host fact %s marks compatibility_only without diagnostic-only classification", name))
		}
		if prior, ok := before[name]; !ok {
			differences = append(differences, fmt.Errorf("host fact %s marks compatibility_only without a released baseline signature", name))
		} else if !keepsReleasedFact(prior, decl.signature()) {
			differences = append(differences, fmt.Errorf("host fact %s marks compatibility_only with signature differing from released baseline", name))
		}
	}
	return errors.Join(differences...)
}

func codeVocabulary(source releaseSource) (map[string]codeSignature, error) {
	raw, err := source.show("schemas/guidance_registry.json")
	if err != nil {
		return nil, err
	}
	var document struct {
		Codes map[string]codeSignature `json:"hint_codes"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	if document.Codes == nil {
		return map[string]codeSignature{}, nil
	}
	return document.Codes, nil
}

// checkVocabulary names every name that was removed without a successor or no
// longer keeps what was released. A successor is available when it is still active
// or, for host facts, part of the portable vocabulary the capability document does
// not list.
func checkVocabulary[T any](kind string, before, after map[string]T, retired map[string]retirementSuccessors, keeps func(released, current T) bool, external func(string) bool) error {
	var differences []error
	for _, name := range slices.Sorted(maps.Keys(retired)) {
		successors := retired[name]
		if len(successors.Names) == 0 && successors.Contract == nil {
			differences = append(differences, fmt.Errorf("retired %s %s has no named successor", kind, name))
		}
		if _, active := after[name]; active {
			differences = append(differences, fmt.Errorf("retired %s %s was reused", kind, name))
		}
		for _, successor := range successors.Names {
			if _, ok := after[successor]; !ok && (external == nil || !external(successor)) {
				differences = append(differences, fmt.Errorf("retired %s %s names unavailable successor %s", kind, name, successor))
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if current, exists := after[name]; exists {
			if !keeps(before[name], current) {
				differences = append(differences, fmt.Errorf("%s %s changed its signature", kind, name))
			}
		} else if _, ok := retired[name]; !ok {
			differences = append(differences, fmt.Errorf("%s %s was removed without a named successor", kind, name))
		}
	}
	return errors.Join(differences...)
}
