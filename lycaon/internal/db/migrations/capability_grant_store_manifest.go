package migrations

import (
	"crypto/sha256"
	"fmt"
)

const capabilityGrantStoreShape = "0000000000000000000000000000000000000000000000000000000000000000"

var capabilityGrantStoreStep = Step{
	ID:       "capability-grant-store",
	From:     Baseline{Revision: 5, Shape: localPortGrantShape},
	To:       Baseline{Revision: 5, Shape: capabilityGrantStoreShape},
	Checksum: "d75e0e7cb2e06b8d535fcb405c268218264402e503be7f89262e9650c6bbb01c",
}

// WithCapabilityGrantStore extends every registered format through local-port-grant
// to rewrite legacy socket_chat, direct_ip_chat, and permit deltas into unified
// generic_grant records and constrain chat_grants to generic_grant and ask_quiet.
func (r *Registry) WithCapabilityGrantStore(target Baseline) (*Registry, error) {
	previous := capabilityGrantStoreStep.From
	sealed, err := r.WithLocalPortGrant(previous)
	if err != nil {
		return nil, err
	}
	part := CapabilityGrantStore()
	if target != capabilityGrantStoreStep.To || fmt.Sprintf("%x", sha256.Sum256(part.Source)) != capabilityGrantStoreStep.Checksum {
		return nil, fmt.Errorf("unrecognized capability grant store format (got %s, want %s; checksum got %x, want %s)", target.Shape, capabilityGrantStoreStep.To.Shape, sha256.Sum256(part.Source), capabilityGrantStoreStep.Checksum)
	}
	sealed.formatSteps[previous] = composeStep(capabilityGrantStoreStep, part)
	sealed.current = target
	return sealed, nil
}
