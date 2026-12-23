package recordrelations

import "testing"

func TestWriteSpecCanonicalizeAndPredicates(t *testing.T) {
	spec := (WriteSpec{
		Relation:         "Plan_Checks",
		Forms:            []WriteForm{WriteFormInsert, WriteFormInsertSelect, WriteFormUpdate},
		HostColumns:      []string{"ID", "Decision"},
		ImmutableColumns: []string{"Kind"},
		UpdateColumns:    []string{"Label", "State"},
		PermanentRows:    true,
		IDColumn:         "ID",
		Defaults:         map[string]any{"Decision": "unverified"},
		Effect:           EffectHostState,
	}).Canonicalize()

	if spec.Relation != "plan_checks" {
		t.Fatalf("Relation=%q, want plan_checks", spec.Relation)
	}
	if spec.Settles != SettleCommit {
		t.Fatalf("Settles=%q, want %q", spec.Settles, SettleCommit)
	}
	if spec.IDColumn != "id" {
		t.Fatalf("IDColumn=%q, want id", spec.IDColumn)
	}
	if spec.Defaults["decision"] != "unverified" {
		t.Fatalf("Defaults[decision]=%v, want unverified", spec.Defaults["decision"])
	}
	if !spec.AllowsForm(WriteFormInsert) || !spec.AllowsForm(WriteFormInsertSelect) || spec.AllowsForm(WriteFormDelete) {
		t.Fatalf("unexpected AllowsForm results for %+v", spec.Forms)
	}
	for _, col := range []string{"id", "ID", "decision", "rowid", "ROWID", "oid", "_rowid_"} {
		if !spec.IsHostColumn(col) {
			t.Fatalf("IsHostColumn(%q)=false, want true", col)
		}
	}
	if spec.IsHostColumn("label") {
		t.Fatal("IsHostColumn(label)=true, want false")
	}
	if !spec.IsColumnImmutable("kind") || !spec.IsColumnImmutable("KIND") || spec.IsColumnImmutable("label") {
		t.Fatal("unexpected IsColumnImmutable result")
	}
	if !spec.AllowsUpdateColumn("label") || !spec.AllowsUpdateColumn("STATE") {
		t.Fatal("expected label and state to be updatable")
	}
	if spec.AllowsUpdateColumn("kind") || spec.AllowsUpdateColumn("id") || spec.AllowsUpdateColumn("other") {
		t.Fatal("expected kind, id, and unlisted columns to be non-updatable")
	}

	imm := (WriteSpec{
		Relation:      "plan_checks",
		Forms:         []WriteForm{WriteFormInsert},
		ImmutableRows: true,
		Settles:       SettleInvocationEnd,
	}).Canonicalize()
	if imm.Settles != SettleInvocationEnd {
		t.Fatalf("Settles=%q, want invocation_end", imm.Settles)
	}
	if imm.AllowsUpdateColumn("label") {
		t.Fatal("ImmutableRows must refuse all updates")
	}
}
