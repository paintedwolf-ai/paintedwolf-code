package promptinput

import (
	"encoding/json"
	"fmt"
	"strings"
)

// TurnKind is who opened a turn. It is declared when the input is built and
// stored with it; every consumer branches on it, never on which optional
// payload is present.
type TurnKind string

const (
	// TurnUser is a person's prompt.
	TurnUser TurnKind = "user"
	// TurnRecovery is a person's request to recover an interrupted turn; it
	// carries Recovery.
	TurnRecovery TurnKind = "recovery"
	// TurnHostSignal is a host-opened turn; it carries HostSignal.
	TurnHostSignal TurnKind = "host_signal"
)

// turnKindFacts declares each turn kind once with the one payload it carries
// and whether it may open a worker job's assignment row.
var turnKindFacts = []struct {
	kind             TurnKind
	recovery         bool
	hostSignal       bool
	workerAssignment bool
}{
	{TurnUser, false, false, true},
	{TurnRecovery, true, false, false},
	{TurnHostSignal, false, true, false},
}

// AllTurnKinds lists every turn kind in declaration order.
func AllTurnKinds() []TurnKind {
	out := make([]TurnKind, 0, len(turnKindFacts))
	for _, fact := range turnKindFacts {
		out = append(out, fact.kind)
	}
	return out
}

// Validate refuses an unknown kind and a kind whose own payload is missing or
// that carries another kind's payload.
func (in Input) Validate() error {
	for _, fact := range turnKindFacts {
		if fact.kind != in.TurnKind {
			continue
		}
		if fact.recovery != (in.Recovery != nil) || fact.hostSignal != (in.HostSignal != nil) {
			return fmt.Errorf("%s turn carries the wrong recovery or host signal payload", in.TurnKind)
		}
		if in.WorkerAssignment && (!fact.workerAssignment || in.Continuation || strings.TrimSpace(in.WorkerJobID) == "") {
			return fmt.Errorf("%s turn cannot open a worker assignment here", in.TurnKind)
		}
		return nil
	}
	return fmt.Errorf("unknown turn kind %q", in.TurnKind)
}

// IsHostTurn reports whether the host opened the turn.
func (in Input) IsHostTurn() bool { return in.TurnKind == TurnHostSignal }

// IsRecoveryTurn reports whether the turn recovers an interrupted one.
func (in Input) IsRecoveryTurn() bool { return in.TurnKind == TurnRecovery }

// IsUserTurn reports whether a person's prompt opened the turn.
func (in Input) IsUserTurn() bool { return in.TurnKind == TurnUser }

// ReceiptIdentity is the input a host receipt's digest covers. The kind is
// left out: the payloads the digest covers already fix it, so receipts
// admitted before the kind was stored keep their identity.
func (in Input) ReceiptIdentity() Input {
	in.TurnKind = ""
	return in
}

// releasedTurnKind reads the journal shape v1.0.2 wrote: the same input
// without a stored kind, where the payload it carried was the kind's only
// record. decodeJournal reads it once; a shape no kind declares is refused.
func releasedTurnKind(in Input) (TurnKind, error) {
	for _, fact := range turnKindFacts {
		if fact.recovery == (in.Recovery != nil) && fact.hostSignal == (in.HostSignal != nil) {
			return fact.kind, nil
		}
	}
	return "", fmt.Errorf("released journal carries both a host signal and a recovery")
}

func decodeJournal(data string, in *Input) error {
	var probe struct {
		TurnKind *TurnKind `json:"turn_kind"`
	}
	if err := json.Unmarshal([]byte(data), &probe); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(data), in); err != nil {
		return err
	}
	if probe.TurnKind != nil {
		return nil
	}
	kind, err := releasedTurnKind(*in)
	if err != nil {
		return err
	}
	in.TurnKind = kind
	return nil
}
