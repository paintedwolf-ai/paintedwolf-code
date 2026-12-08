package promptinput

import (
	"encoding/json"
	"fmt"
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

// AllTurnKinds lists every turn kind.
func AllTurnKinds() []TurnKind { return []TurnKind{TurnUser, TurnRecovery, TurnHostSignal} }

// Validate refuses an unknown kind and a kind whose own payload is missing or
// that carries another kind's payload.
func (in Input) Validate() error {
	switch in.TurnKind {
	case TurnUser:
		if in.Recovery != nil || in.HostSignal != nil {
			return fmt.Errorf("user turn carries a recovery or host signal payload")
		}
	case TurnRecovery:
		if in.Recovery == nil || in.HostSignal != nil {
			return fmt.Errorf("recovery turn needs exactly its recovery payload")
		}
	case TurnHostSignal:
		if in.HostSignal == nil || in.Recovery != nil {
			return fmt.Errorf("host turn needs exactly its host signal")
		}
	default:
		return fmt.Errorf("unknown turn kind %q", in.TurnKind)
	}
	return nil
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

// releasedTurnKind reads the journal shape released builds wrote: the same input
// without a stored kind, when the optional payload alone said who opened the
// turn. decodeJournal reads it once, through releasedTurnKind.
func releasedTurnKind(in Input) (TurnKind, error) {
	switch {
	case in.HostSignal != nil && in.Recovery != nil:
		return "", fmt.Errorf("released journal carries both a host signal and a recovery")
	case in.HostSignal != nil:
		return TurnHostSignal, nil
	case in.Recovery != nil:
		return TurnRecovery, nil
	default:
		return TurnUser, nil
	}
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
