package migrations

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
)

const progressVerificationShape = "08f4fd44abb9a8f5b415abb7be514907da02647c43ad9ca59928174c0356dc5b"

var progressVerificationStep = Step{
	ID:       "progress-verification",
	From:     Baseline{Revision: 5, Shape: recoveryFormatTargetShape},
	To:       Baseline{Revision: 5, Shape: progressVerificationShape},
	Checksum: "ed68a0dca7e987aea81e0316122e5d129f0a03795f9179200de6e367ee758853",
}

//go:embed progress_verification.sql
var progressVerificationSQL []byte

// WithProgressVerification extends every registered format through the sealed
// predecessor. Existing migration identities and checksums retain their meaning.
func (r *Registry) WithProgressVerification(target Baseline) (*Registry, error) {
	previous := progressVerificationStep.From
	sealed, err := r.WithRecoveryFormat(previous)
	if err != nil {
		return nil, err
	}
	if target != progressVerificationStep.To || fmt.Sprintf("%x", sha256.Sum256(progressVerificationSQL)) != progressVerificationStep.Checksum {
		return nil, fmt.Errorf("unrecognized progress verification storage format")
	}
	sealed.formatSteps[previous] = composeStep(progressVerificationStep, formatSQL(progressVerificationSQL, recoveryStorageWriteBytes))
	sealed.current = target
	return sealed, nil
}
