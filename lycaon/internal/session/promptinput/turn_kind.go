package promptinput

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/session/turnkind"
)

// Validate refuses an unknown kind and a kind whose own payload is missing or
// that carries another kind's payload.
func (in Input) Validate() error {
	for _, fact := range turnkind.Facts() {
		if fact.Kind != in.TurnKind {
			continue
		}
		if fact.Recovery != (in.Recovery != nil) || fact.HostSignal != (in.HostSignal != nil) {
			return fmt.Errorf("%s turn carries the wrong recovery or host signal payload", in.TurnKind)
		}
		if in.WorkerAssignment && (!fact.WorkerAssignment || in.Continuation || strings.TrimSpace(in.WorkerJobID) == "") {
			return fmt.Errorf("%s turn cannot open a worker assignment here", in.TurnKind)
		}
		return nil
	}
	return fmt.Errorf("unknown turn kind %q", in.TurnKind)
}

// IsHostTurn reports whether the host opened the turn.
func (in Input) IsHostTurn() bool { return in.TurnKind == turnkind.HostSignal }

// IsRecoveryTurn reports whether the turn recovers an interrupted one.
func (in Input) IsRecoveryTurn() bool { return in.TurnKind == turnkind.Recovery }

// IsUserTurn reports whether a person's prompt opened the turn.
func (in Input) IsUserTurn() bool { return in.TurnKind == turnkind.User }

func decodeJournal(data string, in *Input) error {
	var stored Input
	if err := json.Unmarshal([]byte(data), &stored); err != nil {
		return err
	}
	if err := stored.Validate(); err != nil {
		return err
	}
	*in = stored
	return nil
}
