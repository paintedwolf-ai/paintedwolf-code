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
			if !CanRun(t.Context(), words, recordrelations.Reach{CommandExecution: true, LoopbackProbe: true}) {
				t.Errorf("a reader of every kind cannot run %q", words[3])
			}
			withheld := recordrelations.Reach{CommandExecution: true, LoopbackProbe: true, DeniedKinds: map[recordrelations.Kind]bool{rel.Kind: true}}
			if CanRun(t.Context(), words, withheld) {
				t.Errorf("a reader without %s records can run %q", rel.Kind, words[3])
			}
		})
	}
	if checked == 0 {
		t.Fatal("no session record relation is compiled")
	}
}
