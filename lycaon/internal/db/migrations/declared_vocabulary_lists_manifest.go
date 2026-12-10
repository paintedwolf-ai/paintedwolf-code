package migrations

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
)

const declaredVocabularyListsShape = "923670d36d67a1d452dab8a0c669cc4b26a39a70bf9a171053d06b1c0e3234e6"

//go:embed declared_vocabulary_lists.sql
var declaredVocabularyListsSQL []byte

var declaredVocabularyListsStep = Step{
	ID:       "declared-vocabulary-lists",
	From:     Baseline{Revision: 5, Shape: sessionEntrySlotsShape},
	To:       Baseline{Revision: 5, Shape: declaredVocabularyListsShape},
	Checksum: "1b3f1a9f5f0f6c05b480793cdc5a923f1388f8d309e119adde5b2a5df8a2ee2a",
}

func declaredVocabularyListsPart() Part {
	return Part{
		Source:        append(append(append(append([]byte{}, declaredVocabularyListsImplementation...), declaredVocabularyListsSQL...), declaredVocabularyListsRebuildSQL...), tableRebuildImplementation...),
		RebuildTables: true,
		Writes:        declaredVocabularyListsWrites,
		Apply:         applyDeclaredVocabularyLists,
	}
}

// WithDeclaredVocabularyLists extends every registered revision-5 format
// through session entry slots so the status lists the schema keeps are the
// ones their vocabularies declare, and checkpoints record whether their
// resolution carries guidance.
func (r *Registry) WithDeclaredVocabularyLists(target Baseline) (*Registry, error) {
	previous := declaredVocabularyListsStep.From
	sealed, err := r.WithSessionEntrySlots(previous)
	if err != nil {
		return nil, err
	}
	part := declaredVocabularyListsPart()
	if target != declaredVocabularyListsStep.To || fmt.Sprintf("%x", sha256.Sum256(part.Source)) != declaredVocabularyListsStep.Checksum {
		return nil, fmt.Errorf("unrecognized declared vocabulary lists storage format (got %s, want %s)", target.Shape, declaredVocabularyListsStep.To.Shape)
	}
	sealed.formatSteps[previous] = composeStep(declaredVocabularyListsStep, part)
	sealed.current = target
	return sealed, nil
}
