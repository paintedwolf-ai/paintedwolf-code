package relation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Origin identifies the host action which requested an edit. It contains no
// conversation text and is never derived from SQL or a later review session.
type Origin struct {
	SessionID, Agent, MessageID, ToolCallID string
	Turn                                    int
}

// Intent is an immutable, host-identified selection committed by one
// statement. Exactly one operation must be present. Ordinal identifies the
// publication within the operation and Statement selects within the batch.
type Intent struct {
	Origin                                  Origin `json:",omitzero"`
	PlanID, RootID, OperationID, SnapshotID string
	Ordinal, Statement                      int
	Rename                                  *Rename
	Retarget                                []Retarget
}

// Outbox returns the identity and exact durable bytes used by both the SQL
// outbox and the review ledger. The ID itself is assigned after encoding.
func (in Intent) Outbox() (string, []byte, error) {
	in.PlanID = ""
	payload, err := json.Marshal(in)
	if err != nil {
		return "", nil, err
	}
	id := sha256.Sum256(payload)
	return hex.EncodeToString(id[:]), payload, nil
}

func (in Intent) ValidID() bool {
	id, _, err := in.Outbox()
	return err == nil && id == in.PlanID
}

type Rename struct{ DefinitionID, NewName string }
type Retarget struct{ SiteID, ExpectedCalleeID, ReplacementID string }

// Planner derives proposed changes against the source lease only.
// It cannot publish changes or mint reviewed editor versions.
type Planner interface {
	EditCapabilities(context.Context) ([][]any, error)
	Preview(context.Context, Intent) (Preview, error)
}

// A refusal has a Reason and no hunks. Digest binds the proposed edits and
// intent. Each hunk has the SHA-256 of the original source file and a half-open
// byte interval. Review must separately acquire actual editor bases.
type Preview struct {
	Digest, Reason string
	Hunks          []Hunk
}

// The reasons of a preview whose source could not be read in full. Every other
// refusal is about what the source holds.
const (
	IncompleteInventory = "incomplete_inventory"
	IncompleteSource    = "incomplete_source"
	IncompleteRecheck   = "incomplete_recheck"
)

// Incomplete reports a refusal that does not show what the source holds.
func Incomplete(reason string) bool {
	return reason == IncompleteInventory || reason == IncompleteSource || reason == IncompleteRecheck
}

type Hunk struct {
	Path, EvidenceID, Replacement, Original, Digest string
	Start, End                                      int
}
