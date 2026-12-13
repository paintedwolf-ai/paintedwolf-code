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
