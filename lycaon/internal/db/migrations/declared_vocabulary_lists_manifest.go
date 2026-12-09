package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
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
	Checksum: "5cd03ff9588ceb9719828260e13a9f0f5b5003304422adb7b9bb6b51711abf01",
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
