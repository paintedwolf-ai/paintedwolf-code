package toolcontract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
)

var operationLanguage = sync.OnceValues(func() (LanguageCatalog, error) {
	return DecodeLanguageCatalog([]byte(languageV1JSON))
})

func cloneCompiledLanguageV1() (LanguageCatalog, error) {
	catalog, err := operationLanguage()
	if err != nil {
		return LanguageCatalog{}, err
	}
	return cloneLanguageCatalog(catalog), nil
}

// ReadOnlyLanguageV1 returns the shared compiled catalog snapshot without cloning.
// Callers must treat the returned slices and maps as immutable.
func ReadOnlyLanguageV1() (LanguageCatalog, error) {
	return operationLanguage()
}

// CatalogCommand returns the frozen catalog's declaration of a command, which
// callers must treat as immutable.
func CatalogCommand(name string) (CommandSpecification, error) {
	catalog, err := operationLanguage()
	if err != nil {
		return CommandSpecification{}, err
	}
	for _, command := range catalog.Commands {
		if command.Name == name {
			return command, nil
		}
	}
	return CommandSpecification{}, fmt.Errorf("the command catalog declares no %q", name)
}

var languageDigest = sync.OnceValue(func() string {
	sum := sha256.Sum256([]byte(languageV1JSON))
	return hex.EncodeToString(sum[:])
})

// LanguageCatalogDigest identifies exact frozen compiled language facts.
func LanguageCatalogDigest() string { return languageDigest() }

// ToolOperation compiles a retained interface from its existing schema and
// invocation contract, attaching selected command forms from the same catalog.
// This declaration grants no capability to execute it.
func ToolOperation(name string, schema json.RawMessage, contract Contract) (OperationDefinition, error) {
	catalog, err := operationLanguage()
	if err != nil {
		return OperationDefinition{}, err
	}
	var commands []CommandSpecification
	for _, disposition := range catalog.Tools {
		if disposition.Tool != name {
			continue
		}
		for _, command := range catalog.Commands {
			for _, declared := range disposition.CommandForms {
				if command.Name == declared {
					commands = append(commands, command)
					break
				}
			}
		}
	}
	for _, command := range commands {
		if err := command.CompileEffectModes(); err != nil {
			return OperationDefinition{}, fmt.Errorf("tool %q: %w", name, err)
		}
	}
	return NewOperationDefinition(OperationFacts{
		Identity: name, Version: 1, Contract: contract, Arguments: schema, Commands: commands,
		Streams:   StreamContract{Input: "typed arguments; command byte contract per attached form", Output: "retained owner projection; command byte encoding per form", Error: "typed owner rejection; prose is diagnostic", Statuses: map[int]string{0: "owner terminal outcome; command statuses per form"}},
		Resources: catalog.Language.Limits, ProgressGate: ProgressExistingAdmission, RejectionContract: name,
	})
}
