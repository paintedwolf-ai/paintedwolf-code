package coordinationrecords

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/findings/findingstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The reader claims a complete answer, so a long session keeps its first rows.
func TestEveryFindingOfTheSessionIsRead(t *testing.T) {
	store := findingstest.New(t, "s")
	const posted = 250
	for i := range posted {
		_, err := store.Append(t.Context(), "s", "coordinator", fmt.Sprint("note ", i), "a.go", "")
		testutil.FailErr(t, "post finding", err)
	}
	var readers recordrelations.Readers
	Bind(&readers, Deps{SessionID: "s", Findings: store})
	rows, _, err := readers.SharedFindings(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read findings", err)
	if len(rows) != posted || rows[0].Summary != "note 0" {
		t.Fatalf("read %d of %d findings", len(rows), posted)
	}
}
