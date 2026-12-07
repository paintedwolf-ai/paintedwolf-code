package migrations

import (
	"crypto/sha256"
	"fmt"
)

const localPortGrantShape = "6cfb1dfe42d9974ff345bfe53343316feda84b4803c48b56c4819fb214a52a66"

var localPortGrantStep = Step{
	ID:       "local-port-grant",
	From:     Baseline{Revision: 5, Shape: pathGrantRecordShape},
	To:       Baseline{Revision: 5, Shape: localPortGrantShape},
	Checksum: "3e90ab4939cb957b8931d94a9ebd61be1f6f3317976f273470b6b6a8bd48a1c3",
}

// WithLocalPortGrant extends every registered format through path-grant-record
// to rewrite legacy local_listen_chat and loopback_connect_chat deltas into
// unified generic_grant records with a local_port predicate and constrain
// chat_grants to the remaining kinds.
func (r *Registry) WithLocalPortGrant(target Baseline) (*Registry, error) {
	previous := localPortGrantStep.From
	sealed, err := r.WithPathGrantRecord(previous)
	if err != nil {
		return nil, err
	}
	part := LocalPortGrant()
	if target != localPortGrantStep.To || fmt.Sprintf("%x", sha256.Sum256(part.Source)) != localPortGrantStep.Checksum {
		return nil, fmt.Errorf("unrecognized local port grant storage format (got %s, want %s; checksum got %x, want %s)", target.Shape, localPortGrantStep.To.Shape, sha256.Sum256(part.Source), localPortGrantStep.Checksum)
	}
	sealed.formatSteps[previous] = composeStep(localPortGrantStep, part)
	sealed.current = target
	return sealed, nil
}
