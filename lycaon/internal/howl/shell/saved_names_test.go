package shell

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

// A saved table may share its name with a record relation. Reading it reads no
// records, so it needs no approval for them and may be written.
func TestSavedTableWithARelationsNameIsNoRecord(t *testing.T) {
	h := newRecordsHost(t)
	h.reach.AskKinds = map[recordrelations.Kind]bool{recordrelations.SessionKind: true}
	asked := 0
	h.reach.AdmitAsk = func(context.Context, []recordrelations.Kind, []recordrelations.Name) error {
		asked++
		return recordrelations.ErrAskDenied
	}
	_, out, err := h.run("op", recordcommitstest.Relations(), mainPath,
		"CREATE TABLE tasks(note); INSERT INTO tasks VALUES ('mine'); UPDATE tasks SET note = note || '!'; SELECT note FROM tasks")
	testutil.FailErr(t, "use a table named like a relation", err)
	if out != "mine!" || asked != 0 {
		t.Fatalf("read %q after %d questions", out, asked)
	}
}
