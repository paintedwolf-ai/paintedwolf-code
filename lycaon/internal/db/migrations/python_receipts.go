package migrations

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
)

const pythonReceiptsShape = "7dd59005726fd02ed3aa8ebb47dffa661a84bcbb9115fcc2e9a58bad48378d7e"

var pythonReceiptsStep = Step{
	ID:       "python-receipts",
	From:     Baseline{Revision: 5, Shape: progressVerificationShape},
	To:       Baseline{Revision: 5, Shape: pythonReceiptsShape},
	Checksum: "add370cfa517bd3449214d2e2f3f720d1af5b8ada88e1905dcc891bee17b5763",
}

//go:embed python_receipts.sql
var pythonReceiptsSQL []byte

// WithPythonReceipts extends every registered format through the sealed
// predecessor to add the python_receipts table.
func (r *Registry) WithPythonReceipts(target Baseline) (*Registry, error) {
	previous := pythonReceiptsStep.From
	sealed, err := r.WithProgressVerification(previous)
	if err != nil {
		return nil, err
	}
	if target != pythonReceiptsStep.To || fmt.Sprintf("%x", sha256.Sum256(pythonReceiptsSQL)) != pythonReceiptsStep.Checksum {
		return nil, fmt.Errorf("unrecognized python receipts storage format")
	}
	sealed.formatSteps[previous] = composeStep(pythonReceiptsStep, formatSQL(pythonReceiptsSQL, recoveryStorageWriteBytes))
	sealed.current = target
	return sealed, nil
}
