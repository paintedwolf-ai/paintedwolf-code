package migrations

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
)

const watchMatchReceiptShape = "891c96c8f6860d843b2a9b84f46be1225a1e6b7ee42358e50732e4586ee2126e"

var watchMatchReceiptStep = Step{
	ID:       "watch-match-receipt",
	From:     Baseline{Revision: 5, Shape: sessionDeleteReclamationsShape},
	To:       Baseline{Revision: 5, Shape: watchMatchReceiptShape},
	Checksum: "da1d672783126598fff8e3075d7add3fd1fa7e63c400f41cb933b39ac614ca18",
}

//go:embed watch_match_receipt.sql
var watchMatchReceiptSQL []byte

// WithWatchMatchReceipt extends every registered format through session delete
// reclamations to add the nullable receipt_handle column on watch_matches.
func (r *Registry) WithWatchMatchReceipt(target Baseline) (*Registry, error) {
	previous := watchMatchReceiptStep.From
	sealed, err := r.WithSessionDeleteReclamations(previous)
	if err != nil {
		return nil, err
	}
	if target != watchMatchReceiptStep.To || fmt.Sprintf("%x", sha256.Sum256(watchMatchReceiptSQL)) != watchMatchReceiptStep.Checksum {
		return nil, fmt.Errorf("unrecognized watch match receipt storage format (got %s, want %s)", target.Shape, watchMatchReceiptStep.To.Shape)
	}
	sealed.formatSteps[previous] = composeStep(watchMatchReceiptStep, formatSQL(watchMatchReceiptSQL, 0))
	sealed.current = target
	return sealed, nil
}
