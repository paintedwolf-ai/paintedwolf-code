package admit

import (
	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite"
	"testing"
)

// Even on a connection with a trigger, its writes cannot become requests.
func TestIndirectWritesNeverStageRecordRequests(t *testing.T) {
	rel, ok := recordrelations.Lookup("shared_findings")
	if !ok {
		t.Fatal("unknown shared findings relation")
	}
	p := Policy{Records: true, WritableRecords: map[string]recordrelations.Relation{"shared_findings": rel}}
	for _, code := range []sqlite.AuthorizerActionCode{sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete} {
		plan := &Plan{}
		a := Action{Code: code, Database: "main", X: "shared_findings", Origin: "indirect"}
		r := p.checkRecordWriteRefusal(plan, a)
		if r == nil || r.RequestInvalid == nil || r.RequestInvalid.Trigger != a.Origin || r.RequestInvalid.Reason != string(recordrelations.ReasonSchemaProtected) || plan.HasRequestWrites() {
			t.Fatalf("%v via trigger: %+v plan %+v", code, r, plan)
		}
		a.Database, a.X = "temp", "user_table"
		if r := p.checkRecordWriteRefusal(plan, a); r != nil {
			t.Fatalf("local write %v: %+v", code, r)
		}
	}
}
