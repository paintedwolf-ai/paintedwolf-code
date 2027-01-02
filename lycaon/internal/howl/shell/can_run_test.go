package shell

import (
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// The statement the host derives for a session record prepares for a reader who
// holds its kind, and for no reader it is withheld from.
func TestDerivedRecordReadsPrepareOnlyForReadersWhoHoldTheKind(t *testing.T) {
	checked := 0
	for _, rel := range recordrelations.All() {
		if rel.Database != recordrelations.RecordsDatabase {
			continue
		}
		where := map[string]string{}
		if rel.Evidence.Carried() {
			for _, column := range rel.Evidence.Identity {
				where[column] = "1"
			}
		}
		for _, required := range rel.Requires {
			where[required.Column] = "1"
		}
		checked++
		t.Run(string(rel.Name), func(t *testing.T) {
			words := []string{"sqlite3", "-readonly", `"$db/records.db"`, schema.RecordRead(rel.Name, where)}
			if !CanRun(t.Context(), words, recordrelations.Reach{CommandExecution: true, LoopbackProbe: true}, TurnWrites{}) {
				t.Errorf("a reader of every kind cannot run %q", words[3])
			}
			for role, actor := range map[string]recordrelations.Topology{
				"worker":   {IsWorker: true, WorkerID: "w"},
				"reviewer": {IsWorker: true, WorkerID: "w", ReviewAssignments: map[string]bool{"a": true}},
			} {
				reach := recordrelations.Reach{CommandExecution: true, LoopbackProbe: true, Topology: actor}
				if got, want := CanRun(t.Context(), words, reach, TurnWrites{}), reach.CanRead(rel.Name); got != want {
					t.Errorf("a %s can run %q = %t, and may read %s = %t", role, words[3], got, rel.Name, want)
				}
			}
			withheld := recordrelations.Reach{CommandExecution: true, Kinds: map[recordrelations.Kind]bool{}}
			if CanRun(t.Context(), words, withheld, TurnWrites{}) {
				t.Errorf("a reader without %s records can run %q", rel.Kind, words[3])
			}
		})
	}
	if checked == 0 {
		t.Fatal("no session record relation is compiled")
	}
}

// A worker's write to its reservations prepares where the turn may make it.
func TestRecordWritePreparesOnlyWhereTheTurnMayMakeIt(t *testing.T) {
	served := TurnWrites{Mode: recordrelations.WriteModeNormal, Serves: func(string) bool { return true }}
	worker := recordrelations.Reach{
		CommandExecution: true, Topology: recordrelations.Topology{IsWorker: true},
		WriteOperations: map[string]bool{"path_reservations.reserve": true, "path_reservations.release": true},
	}
	coordinator := worker
	coordinator.Topology = recordrelations.Topology{}
	for _, statement := range []string{
		"INSERT INTO path_reservations(path) VALUES ('a')",
		"DELETE FROM path_reservations WHERE path = 'a'",
	} {
		words := []string{"sqlite3", `"$db/records.db"`, statement}
		for name, c := range map[string]struct {
			words  []string
			reach  recordrelations.Reach
			writes TurnWrites
			want   bool
		}{
			"worker":      {words, worker, served, true},
			"no service":  {words, worker, TurnWrites{Mode: recordrelations.WriteModeNormal}, false},
			"Ask mode":    {words, worker, TurnWrites{Mode: recordrelations.WriteModeAsk, Serves: served.Serves}, false},
			"coordinator": {words, coordinator, served, false},
			"read-only":   {[]string{"sqlite3", "-readonly", words[1], statement}, worker, served, false},
		} {
			if got := CanRun(t.Context(), c.words, c.reach, c.writes); got != c.want {
				t.Errorf("%s: %q can run = %t, want %t", name, statement, got, c.want)
			}
		}
	}
}

func TestCanRunPreparesMultiStatementTransaction(t *testing.T) {
	served := TurnWrites{Mode: recordrelations.WriteModeNormal, Serves: func(string) bool { return true }}
	coord := recordrelations.Reach{
		CommandExecution: true,
		WriteOperations:  map[string]bool{"fanout_legs.insert": true},
	}
	script := "BEGIN;\nINSERT INTO fanout_legs(agent_type, subject, prompt) VALUES ('path-explorer', 'A', 'Look');\nINSERT INTO fanout_legs(agent_type, subject, prompt) VALUES ('path-explorer', 'B', 'Look');\nCOMMIT;"
	words := []string{"sqlite3", `"$db/records.db"`, script}
	if !CanRun(t.Context(), words, coord, served) {
		t.Fatalf("multi-statement transaction did not prepare for authorized coordinator")
	}
	withoutGrant := recordrelations.Reach{CommandExecution: true}
	if CanRun(t.Context(), words, withoutGrant, served) {
		t.Fatalf("multi-statement transaction prepared without write grant")
	}
}
