package invocation

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// EvidenceKindHostFault marks a receipt the host settled in place of its caller.
const EvidenceKindHostFault = "host_fault"

// SettlementRefusedError reports a settlement the ledger refused. Receipt is
// the host-fault settlement recorded in its place, nil when that could not be
// written either.
type SettlementRefusedError struct {
	ReceiptID string
	Receipt   *api.InvocationReceipt
	Violation error
}

func (e *SettlementRefusedError) Error() string {
	return fmt.Sprintf("invocation receipt %q settlement refused: %v", e.ReceiptID, e.Violation)
}

func (e *SettlementRefusedError) Unwrap() error { return e.Violation }

// hostFaultSettlement closes a receipt as a host fault. The owner's invoked
// fact stands; the stated outcome is what the host could not record.
func hostFaultSettlement(invoked bool) Settlement {
	return Settlement{
		Status: api.InvocationStatusError, Invoked: invoked, EvidenceKind: EvidenceKindHostFault,
		Failure: &api.InvocationFailure{Code: policycode.InvocationSettlementRefused.String(), Class: api.FailureClassHostFault},
	}
}
