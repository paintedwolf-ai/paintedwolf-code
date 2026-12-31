package shell

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

// A saved table may share its name with a record relation. Reading it reads no
// records, so it may be written even when the record kind is unavailable.
func TestSavedTableWithARelationsNameIsNoRecord(t *testing.T) {
	h := newRecordsHost(t)
	h.reach.Kinds = map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
	_, out, err := h.run("op", recordcommitstest.Relations(), mainPath,
		"CREATE TABLE tasks(note); INSERT INTO tasks VALUES ('mine'); UPDATE tasks SET note = note || '!'; SELECT note FROM tasks")
	testutil.FailErr(t, "use a table named like a relation", err)
	if out != "mine!" {
		t.Fatalf("read %q", out)
	}
}
