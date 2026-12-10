package promptinput

import (
	"encoding/json"
	"slices"
	"testing"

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

func (p turnPayload) input(kind TurnKind) Input {
	in := Input{TurnKind: kind, Text: "text"}
	if p.recovery {
		in.Recovery = &api.PromptRecovery{Action: "retry"}
	}
	if p.hostSignal {
		in.HostSignal = &HostSignal{Kind: api.MessageKindHostLoopWake, ID: "signal"}
	}
	return in
}

func declaredTurnKinds(t *testing.T) []TurnKind {
	t.Helper()
	kinds, err := enumvalues.Of[TurnKind]()
	testutil.FailErr(t, "enumerate turn kinds", err)
	return kinds
}

// ownPayload is the payload set each kind declares it carries.
func ownPayload(kind TurnKind) (recovery, hostSignal bool) {
	return kind == TurnRecovery, kind == TurnHostSignal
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
			if in.IsUserTurn() != (kind == TurnUser) || in.IsRecoveryTurn() != (kind == TurnRecovery) || in.IsHostTurn() != (kind == TurnHostSignal) {
				t.Errorf("kind %q payload %s: classifier disagrees with the declared kind", kind, p.name)
			}
		}
	}
}

func TestReceiptIdentityLeavesOutOnlyTheKind(t *testing.T) {
	for _, kind := range declaredTurnKinds(t) {
		recovery, host := ownPayload(kind)
		in := turnPayload{recovery: recovery, hostSignal: host}.input(kind)
		got := in.ReceiptIdentity()
		in.TurnKind = ""
		a, _ := json.Marshal(got)
		b, _ := json.Marshal(in)
		if string(a) != string(b) {
			t.Errorf("kind %q: receipt identity %s, want %s", kind, a, b)
		}
	}
}

func TestJournalKeepsTheStoredKindAndDerivesReleasedJournals(t *testing.T) {
	for _, kind := range declaredTurnKinds(t) {
		recovery, host := ownPayload(kind)
		stored := turnPayload{recovery: recovery, hostSignal: host}.input(kind)
		raw, err := json.Marshal(stored)
		testutil.FailErr(t, "json.Marshal failed", err)
		var current Input
		if err := current.ReadJournal(string(raw)); err != nil || current.TurnKind != kind {
			t.Errorf("stored kind %q: read %q, %v", kind, current.TurnKind, err)
		}

		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			testutil.FailErr(t, "unmarshal JSON document", err)
		}
		delete(fields, "turn_kind")
		released, err := json.Marshal(fields)
		testutil.FailErr(t, "json.Marshal failed", err)
		var derived Input
		if err := derived.ReadJournal(string(released)); err != nil || derived.TurnKind != kind {
			t.Errorf("released journal for %q: derived %q, %v", kind, derived.TurnKind, err)
		}
		if err := derived.Validate(); err != nil {
			t.Errorf("released journal for %q: derived input invalid: %v", kind, err)
		}
	}

	both, err := json.Marshal(turnPayload{recovery: true, hostSignal: true}.input(""))
	testutil.FailErr(t, "json.Marshal failed", err)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(both, &fields); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	delete(fields, "turn_kind")
	ambiguous, _ := json.Marshal(fields)
	for _, data := range []string{string(ambiguous), "{", `{"turn_kind":1}`, `{"text":1}`} {
		var in Input
		if err := in.ReadJournal(data); err == nil {
			t.Errorf("journal %s: read without error", data)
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
				want := kind == TurnUser && !continuation && jobID != ""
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
