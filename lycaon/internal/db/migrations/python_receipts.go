package migrations

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
)

const pythonReceiptsShape = "a83bc58b35fe7bf2ec6c136f12ab18098c66d58bb5610c8330234773f9f66154"

var pythonReceiptsStep = Step{
	ID:       "python-receipts",
	From:     Baseline{Revision: 5, Shape: secretVariablesShape},
	To:       Baseline{Revision: 5, Shape: pythonReceiptsShape},
	Checksum: "add370cfa517bd3449214d2e2f3f720d1af5b8ada88e1905dcc891bee17b5763",
}

//go:embed python_receipts.sql
var pythonReceiptsSQL []byte

// WithPythonReceipts extends every registered format through the sealed
// secret-variables format to add the python_receipts table.
func (r *Registry) WithPythonReceipts(target Baseline) (*Registry, error) {
	previous := pythonReceiptsStep.From
	sealed, err := r.WithSecretVariables(previous)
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
