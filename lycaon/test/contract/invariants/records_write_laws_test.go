package invariants_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// TestRecordWriteDeclarationLaws checks all architecture section 2 laws over
// the bundled profiles, the run-graph ownership vocabulary and the relation
// catalog together.
func TestRecordWriteDeclarationLaws(t *testing.T) {
	t.Parallel()

	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)
	if len(profiles) == 0 {
		t.Fatal("expected at least one bundled tool profile")
	}

	profileNames := map[string]bool{}
	for _, p := range profiles {
		profileNames[p.ID] = true
		for _, k := range p.Records {
			if !recordrelations.ValidKind(k) {
				t.Errorf("profile %q has invalid records kind %q", p.ID, k)
			}
		}
	}

	isToolName := func(name string) bool {
		if _, live := toolcontract.Lookup(name); live {
			return true
		}
		_, retired := toolcontract.Retired(name)
		return retired
	}

	catalog, err := recordrelations.Load()
	contractcheck.FailErr(t, "recordrelations.Load", err)

	// The columns that a requirement joins on decide what a reader reaches.
	type reachKey struct {
		rel recordrelations.Name
		col string
	}
	requiresCols := map[reachKey]bool{}
	for _, r := range recordrelations.All() {
		for _, q := range r.Requires {
			requiresCols[reachKey{r.Name, q.Column}] = true
			requiresCols[reachKey{q.From.Relation, q.From.Column}] = true
		}
	}

	type shapeOrigin struct {
		rel   recordrelations.Name
		shape recordrelations.ColumnShape
	}
	seenShapes := map[string]shapeOrigin{}

	writableCount := 0
	for _, rel := range recordrelations.All() {
		if rel.Write == nil {
			continue
		}
		writableCount++
		w := rel.Write

		if len(w.Operations) == 0 {
			t.Errorf("relation %s write block has zero typed operations", rel.Name)
		}
		for _, op := range w.Operations {
			// Law 2: no owner rule reaches past run-graph ownership.
			if len(op.Owner) == 0 {
				t.Errorf("relation %s operation %s has empty owner", rel.Name, op.ID)
			}
			for _, rule := range op.Owner {
				if !recordrelations.ValidWriteOwnerScope(rule.Role) {
					t.Errorf("relation %s operation %s owner %q reaches past ownership", rel.Name, op.ID, rule.Role)
				}
				// Law 4: no write block names a profile or tool.
				if profileNames[string(rule.Role)] || isToolName(string(rule.Role)) {
					t.Errorf("relation %s operation %s owner %q names a profile or tool", rel.Name, op.ID, rule.Role)
				}
			}
			for _, tok := range []string{string(op.Settles), string(op.Effect)} {
				if profileNames[tok] || isToolName(tok) {
					t.Errorf("relation %s operation %s token %q names a profile or tool", rel.Name, op.ID, tok)
				}
			}
			for _, f := range op.Forms {
				if _, err := recordrelations.ParseWriteForm(f.String()); err != nil {
					t.Errorf("relation %s operation %s form %q is invalid: %v", rel.Name, op.ID, f.Kind, err)
				}
				if profileNames[string(f.Kind)] {
					t.Errorf("relation %s operation %s form %q names a profile", rel.Name, op.ID, f.Kind)
				}
			}
			if strings.TrimSpace(op.Service) == "" {
				t.Errorf("relation %s operation %s missing service", rel.Name, op.ID)
			}
		}

		// Law 3: authority is never an agent column (neither this relation's
		// own reach-shaping requires columns nor its declared job_column).
		for _, col := range rel.Columns {
			spec, ok := w.Columns[col]
			if !ok {
				t.Errorf("relation %s write.columns omits visible column %s", rel.Name, col)
				continue
			}
			if spec.Authority == recordrelations.ColumnAgent {
				if requiresCols[reachKey{rel.Name, col}] || (w.JobColumn != "" && col == w.JobColumn) {
					t.Errorf("relation %s declares reach-key column %s as agent", rel.Name, col)
				}
				// Law 5: one agent-written column name has one shape across relations.
				shape := spec.Shape
				if shape == "" {
					shape = recordrelations.ShapeText
				}
				if prev, exists := seenShapes[col]; exists && prev.shape != shape {
					t.Errorf("agent column %q has conflicting shapes: %s (%s) vs %s (%s)",
						col, prev.rel, prev.shape, rel.Name, shape)
				} else if !exists {
					seenShapes[col] = shapeOrigin{rel: rel.Name, shape: shape}
				}
			}
		}

		if _, ok := catalog.Relations[rel.Name]; !ok {
			t.Errorf("compiled relation %s missing from authored catalog", rel.Name)
		}
	}
	if writableCount == 0 {
		t.Fatal("expected at least one writable relation in record-relations.yaml")
	}
}

// TestRecordWriteDeclarationLawsRejectInvalidCatalogs verifies that each
// architecture section 2 law fails closed on violating declarations.
func TestRecordWriteDeclarationLawsRejectInvalidCatalogs(t *testing.T) {
	t.Parallel()

	boolPtr := func(b bool) *bool { return &b }
	baseEntry := func(w *recordrelations.WriteSpec) recordrelations.Entry {
		return recordrelations.Entry{
			Database:     recordrelations.RecordsDatabase,
			Kind:         recordrelations.CoordinationKind,
			Owner:        "findings",
			Evidence:     recordrelations.Evidence{Kind: recordrelations.NoEvidence},
			Untrusted:    []string{},
			Persistable:  boolPtr(false),
			Completeness: recordrelations.DeliveryOnly,
			Reader:       recordrelations.ReaderNone,
			Write:        w,
		}
	}
	vocab := recordrelations.Vocabulary{
		Owners:        map[string]bool{"findings": true},
		EvidenceKinds: map[string]bool{},
	}

	t.Run("authority_column_as_agent", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`relations:
  bad_rel:
    database: records
    kind: coordination
    owner: findings
    evidence: { kind: none }
    untrusted: []
    persistable: false
    completeness: delivery_only
    reader: none
    write:
      columns:
        session_id: agent
        body: agent
      operations:
        - id: bad_rel.insert
          owner: [{ role: worker_leg }]
          forms: [insert]
          settles: commit
          service: github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append
          effect: host_state
          approval: { unjudged: a fixture }
`)
		if _, err := recordrelations.Parse(raw); err == nil {
			t.Fatal("Parse accepted authority column session_id as agent")
		}
	})

	t.Run("owner_past_ownership", func(t *testing.T) {
		t.Parallel()
		for _, badOwner := range []string{"peer_leg", "other_coordinator_workers", "parent_session"} {
			raw := []byte(`relations:
  bad_rel:
    database: records
    kind: coordination
    owner: findings
    evidence: { kind: none }
    untrusted: []
    persistable: false
    completeness: delivery_only
    reader: none
    write:
      columns:
        body: agent
      operations:
        - id: bad_rel.insert
          owner: [{ role: ` + badOwner + ` }]
          forms: [insert]
          settles: commit
          service: github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append
          effect: host_state
          approval: { unjudged: a fixture }
`)
			if _, err := recordrelations.Parse(raw); err == nil {
				t.Fatalf("Parse accepted owner %q past ownership", badOwner)
			}
		}
	})

	t.Run("overlapping_operations_rejected", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`relations:
  bad_rel:
    database: records
    kind: coordination
    owner: findings
    evidence: { kind: none }
    untrusted: []
    persistable: false
    completeness: delivery_only
    subject: none
    reader: none
    write:
      label: Save notes
      columns:
        body: agent
      operations:
        - id: bad_rel.a
          owner: [{ role: worker_leg }]
          forms: [insert]
          settles: commit
          service: github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append
          effect: host_state
          facts: []
          approval: { unjudged: a fixture }
          label: Save a note
          several: Save notes
          chat: { step: true }
        - id: bad_rel.b
          owner: [{ role: worker_leg }]
          forms: [insert]
          settles: commit
          service: github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append
          effect: host_state
          facts: []
          approval: { unjudged: a fixture }
          label: Save a note
          several: Save notes
          chat: { step: true }
`)
		if _, err := recordrelations.Parse(raw); err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("Parse overlapping operations err = %v, want overlap error", err)
		}
	})

	t.Run("conflicting_column_shapes_across_relations", func(t *testing.T) {
		t.Parallel()
		cat := recordrelations.Catalog{
			Relations: map[recordrelations.Name]recordrelations.Entry{
				"rel_a": baseEntry(&recordrelations.WriteSpec{
					Columns: map[string]recordrelations.WriteColumnSpec{
						"payload": {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeText},
					},
					Operations: []recordrelations.WriteOperation{{
						Approval: recordrelations.RowApproval{Unjudged: "a fixture"},
						ID:       "rel_a.insert",
						Owner:    []recordrelations.WriteOwnerRule{{Role: recordrelations.OwnerWorkerLeg}},
						Forms:    []recordrelations.WriteFormSpec{{Kind: recordrelations.WriteFormInsert}},
						Settles:  recordrelations.SettleCommit,
						Service:  "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
						Effect:   recordrelations.EffectHostState,
					}},
				}),
				"rel_b": baseEntry(&recordrelations.WriteSpec{
					Columns: map[string]recordrelations.WriteColumnSpec{
						"payload": {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeJSON},
					},
					Operations: []recordrelations.WriteOperation{{
						Approval: recordrelations.RowApproval{Unjudged: "a fixture"},
						ID:       "rel_b.insert",
						Owner:    []recordrelations.WriteOwnerRule{{Role: recordrelations.OwnerWorkerLeg}},
						Forms:    []recordrelations.WriteFormSpec{{Kind: recordrelations.WriteFormInsert}},
						Settles:  recordrelations.SettleCommit,
						Service:  "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
						Effect:   recordrelations.EffectHostState,
					}},
				}),
			},
		}
		tables := map[recordrelations.Name]recordrelations.Table{
			"rel_a": {Database: recordrelations.RecordsDatabase, Columns: []recordrelations.Column{{Name: "payload", Type: "TEXT"}}},
			"rel_b": {Database: recordrelations.RecordsDatabase, Columns: []recordrelations.Column{{Name: "payload", Type: "TEXT"}}},
		}
		if _, err := recordrelations.Close(cat, tables, vocab); err == nil || !strings.Contains(err.Error(), "conflicting shapes") {
			t.Fatalf("Close err = %v, want conflicting shapes error", err)
		}
	})

	t.Run("unknown_field_in_write_block_rejected", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`relations:
  bad_rel:
    database: records
    kind: coordination
    owner: findings
    evidence: { kind: none }
    untrusted: []
    persistable: false
    completeness: delivery_only
    reader: none
    write:
      profiles: [implement]
      columns:
        body: agent
      operations:
        - id: bad_rel.insert
          owner: [{ role: worker_leg }]
          forms: [insert]
          settles: commit
          service: github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append
          effect: host_state
          approval: { unjudged: a fixture }
`)
		if _, err := recordrelations.Parse(raw); err == nil {
			t.Fatal("Parse accepted profiles field inside write block")
		}
	})

	_ = slices.Contains([]string{}, "")
}

func TestRecordWritePolicyAndReleasedDenials(t *testing.T) {
	bundled, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load profiles", err)
	i := slices.IndexFunc(bundled, func(p sandbox.ToolProfile) bool { return p.ID == "coordinator" })
	if i < 0 {
		t.Fatal("missing coordinator")
	}
	p := bundled[i]
	p.DenyTools = []string{"task"}
	p.DenyRecordWriteOperations, err = sandbox.TranslateReleasedSelectors(p.DenyTools, nil, nil, nil)
	contractcheck.FailErr(t, "translate denials", err)
	p.RecordWriteOperations = append(slices.Clone(p.RecordWriteOperations), "workers.insert")
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{p})
	reach, ok := boundary.ProfileRecordsReach(context.Background(), "session", p.ID, recordrelations.Topology{SessionID: "session"})
	if !ok || reach.WriteOperations["workers.insert"] || !reach.WriteOperations["workers.results_ahead"] || !reach.WriteOperations["workers.stop"] {
		t.Fatalf("profile writes after task denial: %v", reach.WriteOperations)
	}
}

// Whatever a profile grants, a worker starts, instructs and stops no workers.
func TestOnlyTheCoordinatorDirectsWorkers(t *testing.T) {
	directing := []string{"instructions.insert", "workers.insert", "workers.results_ahead", "workers.stop"}
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load profiles", err)
	serves := func(string) bool { return true }
	for _, profile := range profiles {
		profile.RecordWriteOperations, profile.DenyRecordWriteOperations, profile.Records = slices.Clone(directing), nil, nil
		for _, worker := range []bool{true, false} {
			topology := recordrelations.Topology{SessionID: "chat", IsWorker: worker}
			if worker {
				topology.WorkerID, topology.JobID = "worker", "job"
			}
			reach := sandbox.ProfileReach(profile, nil, topology)
			want := directing
			if worker {
				want = nil
			}
			if got := reach.Operations(recordrelations.WriteModeNormal, serves); !slices.Equal(got, want) {
				t.Errorf("%s, worker %t: operations = %v, want %v", profile.ID, worker, got, want)
			}
			for _, rel := range recordrelations.All() {
				if !rel.Name.DirectsWorkers() {
					continue
				}
				if topology.OnlyCoordinatorWrites(rel) != worker {
					t.Errorf("%s, worker %t: %s is left to the coordinator = %t", profile.ID, worker, rel.Name, !worker)
				}
				for _, op := range rel.Write.Operations {
					for _, form := range op.Forms {
						attempt := recordrelations.WriteAttempt{
							Form: form.Kind, Columns: form.Columns, Context: recordrelations.WriteContextForegroundSQLite, Mode: recordrelations.WriteModeNormal,
							TargetRow: map[string]any{"session_id": "chat", "worker_id": "worker"},
						}
						if worker && reach.AuthorizeWrite(rel, attempt).Allowed {
							t.Errorf("%s: a worker may use %s", profile.ID, op.ID)
						}
					}
				}
			}
		}
	}
}
