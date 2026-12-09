package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"fmt"
)

const declaredVocabularyListsShape = "0000000000000000000000000000000000000000000000000000000000000000"

//go:embed declared_vocabulary_lists.sql
var declaredVocabularyListsSQL []byte

var declaredVocabularyListsStep = Step{
	ID:       "declared-vocabulary-lists",
	From:     Baseline{Revision: 5, Shape: sessionEntrySlotsShape},
	To:       Baseline{Revision: 5, Shape: declaredVocabularyListsShape},
	Checksum: "610d01826919acd5e9f4b8e15680217af0343469dc140177d03edb66c240c15f",
}

func declaredVocabularyListsPart() Part {
	return Part{
		Source: declaredVocabularyListsSQL,
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return 0, nil },
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(declaredVocabularyListsSQL))
			return err
		},
	}
}

// WithDeclaredVocabularyLists extends every registered revision-5 format
// through session entry slots so the status lists the schema keeps are the
// ones their vocabularies declare.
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
