package toolcontract

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The stored form never exceeds its ceiling and never hides that it left
// statements out.
func TestDatabaseReadsCountWhatTheyLeaveOut(t *testing.T) {
	for _, statements := range []int{0, 1, 128} {
		reads := &api.CommandDatabaseReads{}
		for i := range statements {
			reads.Statements = append(reads.Statements, api.CommandDatabaseStatement{Index: i + 1, Relations: []string{strings.Repeat("r", 200)}})
		}
		encoded, err := EncodeDatabaseReads(reads)
		testutil.FailErr(t, "encode", err)
		got, err := DecodeDatabaseReads(encoded)
		testutil.FailErr(t, "decode", err)
		if got == nil || encoded == "" || len(encoded) > maxDatabaseReadBytes || len(got.Statements)+got.Omitted != statements {
			t.Errorf("%d statements: %d bytes, %d kept, %d omitted", statements, len(encoded), len(got.Statements), got.Omitted)
		}
	}
	if none, err := DecodeDatabaseReads(""); err != nil || none != nil {
		t.Errorf("not recorded = %+v, %v", none, err)
	}
	if encoded, err := EncodeDatabaseReads(nil); err != nil || encoded != "" {
		t.Errorf("no reads = %q, %v", encoded, err)
	}
}
