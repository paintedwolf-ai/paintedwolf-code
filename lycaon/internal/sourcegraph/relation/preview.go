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
// statement. Exactly one operation must be present. Its identity is what was
// asked, by which host action and of which generation, so asking again through
// another statement or connection is the same request.
type Intent struct {
	Origin                                  Origin `json:",omitzero"`
	PlanID, RootID, OperationID, SnapshotID string
	PreviewOnly                             bool              `json:",omitempty"`
	SourceGeneration                        int64             `json:",omitempty"`
	SourceDigests                           map[string]string `json:",omitempty"`
	Rename                                  *Rename           `json:",omitempty"`
	Retarget                                []Retarget        `json:",omitempty"`
	Apply                                   *Apply            `json:",omitempty"`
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

// Targets names what the request acts on: the definition a rename selects, or
// each call site a retarget changes. One plan covers all of them.
func (in Intent) Targets() []string {
	if in.Rename != nil {
		return []string{in.Rename.DefinitionID}
	}
	targets := make([]string, len(in.Retarget))
	for i, site := range in.Retarget {
		targets[i] = site.SiteID
	}
	return targets
}

func (in Intent) ValidID() bool {
	id, _, err := in.Outbox()
	return err == nil && id == in.PlanID
}

type Rename struct{ DefinitionID, NewName string }
type Retarget struct{ SiteID, ExpectedCalleeID, ReplacementID string }
type Apply struct{ PlanID, Digest string }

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
	Digest       string
	Reason       ReviewReason
	Hunks        []Hunk
	MovedSources []string `json:",omitempty"`
}

type Hunk struct {
	Path, EvidenceID, Replacement, Original, Digest string
	Start, End                                      int
}
