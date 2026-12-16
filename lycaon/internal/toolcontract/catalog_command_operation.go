package toolcontract

import (
	"encoding/json"
	"fmt"
	"sync"
)

// compiledCatalogCommandOperations holds each command's definition for the
// process: every caller passes a specification and limits from the one
// compiled catalog.
var compiledCatalogCommandOperations sync.Map

// CatalogCommandOperation is the definition a program stage binds when it
// runs as its catalog command's own native execution. The dispatcher binds it
// in the run and the pre-run review binds it for the same stage.
func CatalogCommandOperation(spec CommandSpecification, limits []ResourceLimit) (OperationDefinition, error) {
	if cached, ok := compiledCatalogCommandOperations.Load(spec.Name); ok {
		return cached.(OperationDefinition), nil
	}
	contract, ok := Lookup("command")
	if !ok {
		return OperationDefinition{}, fmt.Errorf("command contract missing")
	}
	contract.Owner = spec.Owner
	statuses := map[int]string{}
	for status, meaning := range spec.Statuses {
		var code int
		if _, err := fmt.Sscanf(status, "%d", &code); err == nil {
			statuses[code] = meaning
		}
	}
	if len(statuses) == 0 {
		statuses[0] = "owner terminal outcome"
	}
	definition, err := NewOperationDefinition(OperationFacts{
		Identity: spec.Name, Version: 1, Contract: contract, Arguments: json.RawMessage(`{"type":"object"}`),
		Commands: []CommandSpecification{spec}, Resources: limits,
		Streams:      StreamContract{Input: spec.Encoding, Output: spec.Encoding, Error: "typed owner rejection; prose is diagnostic", Statuses: statuses},
		ProgressGate: ProgressNotRequired, RejectionContract: spec.Name,
	})
	if err != nil {
		return OperationDefinition{}, err
	}
	compiledCatalogCommandOperations.Store(spec.Name, definition)
	return definition, nil
}

// CatalogCommandOf reports the catalog command whose own execution definition
// is: the definition CatalogCommandOperation compiles for the command its
// identity names, matched by digest. An offered tool or the external launch
// sharing that name is not it.
func CatalogCommandOf(definition OperationDefinition) (CommandSpecification, bool) {
	identity := definition.ReadOnlyFacts().Identity
	catalog, err := ReadOnlyLanguageV1()
	if err != nil {
		return CommandSpecification{}, false
	}
	for _, spec := range catalog.Commands {
		if spec.Name != identity {
			continue
		}
		compiled, err := CatalogCommandOperation(spec, catalog.Language.Limits)
		if err != nil || compiled.Digest() != definition.Digest() {
			return CommandSpecification{}, false
		}
		return spec, true
	}
	return CommandSpecification{}, false
}

// LaunchesProcess reports whether any effect mode of the command declares
// external execution.
func (spec CommandSpecification) LaunchesProcess() bool {
	for _, effect := range spec.Effects {
		for _, requirement := range effect.Requires {
			if requirement == "external-exec" {
				return true
			}
		}
	}
	return false
}
