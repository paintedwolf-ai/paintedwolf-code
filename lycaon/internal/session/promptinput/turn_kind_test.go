package promptinput

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/pkg/api"
)

type turnPayload struct {
	name       string
	recovery   bool
	hostSignal bool
}

var turnPayloads = []turnPayload{
	{name: "none"},
	{name: "recovery", recovery: true},
	{name: "host signal", hostSignal: true},
	{name: "both", recovery: true, hostSignal: true},
}

func (p turnPayload) input(kind turnkind.Kind) Input {
	in := Input{TurnKind: kind, Text: "text"}
	if p.recovery {
		in.Recovery = &api.PromptRecovery{Action: "retry"}
	}
	if p.hostSignal {
		in.HostSignal = &HostSignal{Kind: api.MessageKindHostLoopWake, ID: "signal"}
	}
	return in
}

func declaredTurnKinds(t *testing.T) []turnkind.Kind {
	t.Helper()
	kinds, err := enumvalues.Of[turnkind.Kind]()
	testutil.FailErr(t, "enumerate turn kinds", err)
	return kinds
}

// ownPayload is the payload set each kind declares it carries.
func ownPayload(kind turnkind.Kind) (recovery, hostSignal bool) {
	return kind == turnkind.Recovery, kind == turnkind.HostSignal
}

func TestTurnKindValidatesItsOwnPayload(t *testing.T) {
	declared := declaredTurnKinds(t)
	kinds := append(slices.Clone(declared), "", "unknown")
	for _, kind := range kinds {
		known := slices.Contains(declared, kind)
		for _, p := range turnPayloads {
			in := p.input(kind)
			wantRecovery, wantHost := ownPayload(kind)
			wantValid := known && p.recovery == wantRecovery && p.hostSignal == wantHost
			if err := in.Validate(); (err == nil) != wantValid {
				t.Errorf("kind %q payload %s: Validate() = %v, want valid %v", kind, p.name, err, wantValid)
			}
			classified := 0
			for _, is := range []bool{in.IsUserTurn(), in.IsRecoveryTurn(), in.IsHostTurn()} {
				if is {
					classified++
				}
			}
			if want := map[bool]int{true: 1, false: 0}[known]; classified != want {
				t.Errorf("kind %q payload %s: %d classifiers true, want %d", kind, p.name, classified, want)
			}
			if in.IsUserTurn() != (kind == turnkind.User) || in.IsRecoveryTurn() != (kind == turnkind.Recovery) || in.IsHostTurn() != (kind == turnkind.HostSignal) {
				t.Errorf("kind %q payload %s: classifier disagrees with the declared kind", kind, p.name)
			}
		}
	}
}

func TestJournalRequiresConsistentTurnOwnership(t *testing.T) {
	for _, kind := range append(declaredTurnKinds(t), "", "unknown") {
		for _, payload := range turnPayloads {
			in := payload.input(kind)
			raw, err := json.Marshal(in)
			testutil.FailErr(t, "encode input", err)
			restore := turnPayload{hostSignal: true}.input(turnkind.HostSignal)
			err = restore.ReadJournal(string(raw))
			if (err == nil) != (in.Validate() == nil) || (err == nil && restore.TurnKind != kind) {
				t.Errorf("kind %q payload %s: restored %q, %v", kind, payload.name, restore.TurnKind, err)
			}
			var fields map[string]json.RawMessage
			testutil.FailErr(t, "decode fields", json.Unmarshal(raw, &fields))
			delete(fields, "turn_kind")
			raw, err = json.Marshal(fields)
			testutil.FailErr(t, "encode untyped input", err)
			if err := restore.ReadJournal(string(raw)); err == nil {
				t.Errorf("untyped %s input retained %q", payload.name, restore.TurnKind)
			}
		}
	}
}

func TestWorkerAssignmentOpensOnlyAUserTurnOfAJob(t *testing.T) {
	for _, kind := range declaredTurnKinds(t) {
		recovery, host := ownPayload(kind)
		for _, continuation := range []bool{false, true} {
			for _, jobID := range []string{"", "job-1"} {
				in := turnPayload{recovery: recovery, hostSignal: host}.input(kind)
				in.WorkerAssignment, in.Continuation, in.WorkerJobID = true, continuation, jobID
				want := kind == turnkind.User && !continuation && jobID != ""
				if err := in.Validate(); (err == nil) != want {
					t.Errorf("kind %q continuation %v job %q: Validate() = %v, want valid %v", kind, continuation, jobID, err, want)
				}
				if in.RidesQueue() {
					t.Errorf("kind %q: a worker assignment rode the coalescing queue", kind)
				}
			}
		}
	}
}
