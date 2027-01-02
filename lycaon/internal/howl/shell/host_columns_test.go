package shell

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

func TestAnnotateHostColumnsMatchesWriteDeclaration(t *testing.T) {
	t.Parallel()

	for _, table := range []recordrelations.Name{recordrelations.FanoutLegs, recordrelations.Workers, recordrelations.Plan} {
		rel, ok := recordrelations.Lookup(string(table))
		if !ok || rel.Write == nil {
			t.Fatalf("missing writable relation %q", table)
		}
		var defs []string
		for _, col := range rel.Columns {
			defs = append(defs, col+" TEXT NOT NULL")
		}
		ddl := "CREATE TABLE records." + string(table) + "(" + strings.Join(defs, ", ") + ")"
		got := annotateHostColumns(ddl, rel.Write)
		for _, col := range rel.Columns {
			marked := strings.Contains(got, col+" TEXT NOT NULL /* set by host */")
			want := rel.Write.IsHostColumn(col)
			if marked != want {
				t.Errorf("%s.%s: marked=%v, want=%v\nDDL: %s", table, col, marked, want, got)
			}
		}
	}
}

func TestCheckStatementReportsAllHostColumnsAndAllowedColumns(t *testing.T) {
	t.Parallel()

	rel, ok := recordrelations.Lookup(string(recordrelations.FanoutLegs))
	if !ok || rel.Write == nil {
		t.Fatal("missing fanout_legs")
	}
	err := rel.Write.CheckStatement(recordrelations.FanoutLegs, recordrelations.WriteFormInsert, []string{"run_id", "phase_id", "agent_type"}, false)
	hostErr, ok := err.(*recordrelations.HostOwnedError)
	if !ok {
		t.Fatalf("expected *HostOwnedError, got %T (%v)", err, err)
	}
	if strings.Join(hostErr.Columns, ",") != "run_id,phase_id" {
		t.Fatalf("Columns = %v, want [run_id phase_id]", hostErr.Columns)
	}
	if len(hostErr.Allowed) == 0 {
		t.Fatal("Allowed columns empty")
	}
	for _, col := range hostErr.Allowed {
		if rel.Write.IsHostColumn(col) {
			t.Errorf("Allowed contains host column %q", col)
		}
	}
}
