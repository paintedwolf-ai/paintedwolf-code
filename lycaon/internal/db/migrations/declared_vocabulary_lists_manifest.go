package migrations

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
)

const declaredVocabularyListsShape = "c28150e68f84df24e0b988bc3aaf3dc96b678a8b0cefcfa607fcc29afeba1954"

//go:embed declared_vocabulary_lists.sql
var declaredVocabularyListsSQL []byte

var declaredVocabularyListsStep = Step{
	ID:       "declared-vocabulary-lists",
	From:     Baseline{Revision: 5, Shape: sessionEntrySlotsShape},
	To:       Baseline{Revision: 5, Shape: declaredVocabularyListsShape},
	Checksum: "eb2dce8691d8d424d22ba2ff5e63732ff72f6340d44e94bc5563ce63e9dc0cd4",
}

func declaredVocabularyListsPart() Part {
	return Part{
		Source:        append(append(append([]byte{}, declaredVocabularyListsImplementation...), declaredVocabularyListsSQL...), tableRebuildImplementation...),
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
