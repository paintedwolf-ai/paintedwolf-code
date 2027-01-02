package invocation_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestProgramActivitiesKeepLedgerIdentityAndSourceCoordinates(t *testing.T) {
	f := newProgramReceiptFixture(t)
	child := f.child(t)
	f.start(t, child)
	page, err := f.recorder.ReadProgramPage(t.Context(), f.session, f.program, "", 10)
	testutil.FailErr(t, "read activity receipt page", err)
	if len(page.Activities) != 1 || page.Activities[0].ID != child.Invocation().Identity.ExecutionID || page.Activities[0].Spans[0].SourceRef != f.sourceStart.Version.SourceReference {
		t.Fatalf("activity lost ledger identity: %+v", page.Activities)
	}
	if page.Program.ActivityRevision == 0 {
		t.Fatal("missing monotonic trace revision")
	}
	if _, err := f.recorder.ActivitySummary(t.Context(), "other-session", f.program); err == nil {
		t.Fatal("activity summary crossed session boundary")
	}
}

func TestProgramActivityObserverSeesCommittedSettlement(t *testing.T) {
	f := newProgramReceiptFixture(t)
	child := f.child(t)
	f.start(t, child)
	observed := 0
	ctx := invocation.WithActivityObserver(t.Context(), invocation.ActivityObserver{Execution: func(ctx context.Context, program, _ string) {
		page, err := f.recorder.ReadProgramPage(ctx, f.session, program, "", 10)
		testutil.FailErr(t, "read committed activity update", err)
		if page.Activities[0].Outcome != "Finished" {
			t.Fatalf("observed uncommitted outcome: %+v", page.Activities)
		}
		observed++
	}})
	result := toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}
	testutil.FailErr(t, "settle observed child", f.recorder.SettleChild(ctx, child.Invocation().Identity.ExecutionID, toolcontract.ProgramChildSettlement{Result: result, OwnerInvoked: true, DetailReference: "output:done"}))
	if observed != 1 {
		t.Fatalf("updates = %d", observed)
	}
}

func TestProgramActivityObserverSeesCommittedProgramSettlement(t *testing.T) {
	f := newProgramReceiptFixture(t)
	child := f.child(t)
	f.start(t, child)
	result := toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}
	testutil.FailErr(t, "settle child", f.recorder.SettleChild(t.Context(), child.Invocation().Identity.ExecutionID, toolcontract.ProgramChildSettlement{Result: result, OwnerInvoked: true, DetailReference: "output:done"}))
	var settled []string
	ctx := invocation.WithActivityObserver(t.Context(), invocation.ActivityObserver{Settled: func(ctx context.Context, program string) {
		summary, err := f.recorder.ActivitySummary(ctx, f.session, program)
		testutil.FailErr(t, "read settled program", err)
		settled = append(settled, string(summary.State))
	}})
	status := 0
	testutil.FailErr(t, "settle program", f.recorder.SettleProgram(ctx, f.program, toolcontract.ProgramSettlement{State: "completed", Status: &status, DetailReference: "output:program"}))
	if len(settled) != 1 || settled[0] != "completed" {
		t.Fatalf("settlement observations = %v", settled)
	}
}

func TestActivitySummaryCountsRepetitionsBeyondReceiptPage(t *testing.T) {
	f := newProgramReceiptFixture(t)
	child := f.child(t)
	f.start(t, child)
	id := child.Invocation().Identity.ExecutionID
	_, err := f.database.ExecContext(t.Context(), `UPDATE invocation_program_executions SET state='completed',status_code=0,effect_certainty='none' WHERE id=?`, id)
	testutil.FailErr(t, "settle representative", err)
	// Repeated executions share one immutable parser node.
	_, err = f.database.ExecContext(t.Context(), `WITH RECURSIVE repetitions(n) AS (SELECT 2 UNION ALL SELECT n+1 FROM repetitions WHERE n<10705)
 INSERT INTO invocation_program_executions (id,program_id,node_id,ordinal,parent_execution_id,actor_id,scope_json,operation_id,definition_digest,arguments_representation,arguments_digest,arguments_ref,canonical,state,owner,lifecycle,native_command,effect_mode,effect_classes_json,started_at,status_code,effect_certainty)
 SELECT 'repeat-'||n,program_id,node_id,n,parent_execution_id,actor_id,scope_json,operation_id,definition_digest,arguments_representation,arguments_digest,arguments_ref,canonical,'completed',owner,lifecycle,native_command,effect_mode,effect_classes_json,started_at,CASE WHEN n=10705 THEN 1 ELSE 0 END,'none'
 FROM invocation_program_executions,repetitions WHERE id=?`, id)
	testutil.FailErr(t, "record repeated executions", err)
	summary, err := f.recorder.ActivitySummary(t.Context(), f.session, f.program)
	testutil.FailErr(t, "read full activity summary", err)
	if len(summary.Activities) != 1 || summary.Activities[0].ExecutionCount != 10705 || summary.Activities[0].FailedCount != 1 || len(summary.Activities[0].ExecutionIDs) != 1 {
		t.Fatalf("summary lost later repetitions: %+v", summary.Activities)
	}
	first, err := f.recorder.ReadProgramActivityPage(t.Context(), f.session, f.program, id, "", 6)
	testutil.FailErr(t, "read activity page", err)
	if len(first.Executions) != 6 || first.ExecutionsOmitted != 10699 {
		t.Fatalf("activity paging: %+v", first)
	}
	next, err := f.recorder.ReadProgramActivityPage(t.Context(), f.session, f.program, id, first.NextCursor, 6)
	testutil.FailErr(t, "read next activity page", err)
	if len(next.Executions) != 6 || next.Executions[0].ID == first.Executions[0].ID || len(next.Activities) != 1 || next.Activities[0].ID != id {
		t.Fatal("receipt paging changed activity identity")
	}
	if _, err := f.recorder.ReadProgramActivityPage(t.Context(), f.session, f.program, "another-activity", first.NextCursor, 6); err == nil {
		t.Fatal("cursor crossed activity boundary")
	}
}

func TestActivitySummarySeparatesBackgroundLaunchesAndFoldsOrdinaryRows(t *testing.T) {
	f := newProgramReceiptFixture(t)
	child := f.child(t)
	f.start(t, child)
	id := child.Invocation().Identity.ExecutionID
	_, err := f.database.ExecContext(t.Context(), `UPDATE invocation_program_executions SET state='completed',status_code=0,effect_certainty='none' WHERE id=?`, id)
	testutil.FailErr(t, "settle representative", err)
	_, err = f.database.ExecContext(t.Context(), `INSERT INTO invocation_program_executions (id,program_id,node_id,ordinal,parent_execution_id,actor_id,scope_json,operation_id,definition_digest,arguments_representation,arguments_digest,arguments_ref,reviewed_arguments_ref,canonical,state,owner,lifecycle,native_command,effect_mode,effect_classes_json,started_at,status_code,effect_certainty)
 SELECT 'ordinary-repeat',program_id,node_id,2,parent_execution_id,actor_id,scope_json,operation_id,definition_digest,arguments_representation,arguments_digest,arguments_ref,reviewed_arguments_ref,canonical,'completed',owner,lifecycle,native_command,effect_mode,effect_classes_json,started_at,0,'none'
 FROM invocation_program_executions WHERE id=?`, id)
	testutil.FailErr(t, "record folded ordinary execution", err)
	bgOp := toolcontract.ProgramConstructOperation(toolcontract.ConstructBackground)
	for i, launch := range []struct{ id, handle string }{
		{"bg-launch-1", "job:one"},
		{"bg-launch-2", "job:two"},
	} {
		_, err = f.database.ExecContext(t.Context(), `INSERT INTO invocation_program_executions (id,program_id,node_id,ordinal,parent_execution_id,actor_id,scope_json,operation_id,definition_digest,arguments_representation,arguments_digest,arguments_ref,reviewed_arguments_ref,canonical,state,owner,lifecycle,native_command,effect_mode,effect_classes_json,job_handle,started_at,status_code,effect_certainty)
 SELECT ?,program_id,'untaken-node',?,parent_execution_id,actor_id,scope_json,?,definition_digest,arguments_representation,arguments_digest,arguments_ref,reviewed_arguments_ref,canonical,'completed',owner,lifecycle,'',effect_mode,effect_classes_json,?,started_at,0,'none'
 FROM invocation_program_executions WHERE id=?`, launch.id, 3+i, bgOp, launch.handle, id)
		testutil.FailErr(t, "record background launch "+launch.id, err)
	}
	summary, err := f.recorder.ActivitySummary(t.Context(), f.session, f.program)
	testutil.FailErr(t, "read activity summary", err)
	if len(summary.Activities) != 3 {
		t.Fatalf("activities = %+v, want 3 (1 folded ordinary + 2 distinct background launches)", summary.Activities)
	}
	if summary.Activities[0].ID != id || summary.Activities[0].ExecutionCount != 2 || summary.Activities[0].Repetitions != 2 {
		t.Fatalf("folded ordinary activity = %+v", summary.Activities[0])
	}
	if summary.Activities[1].ID != "bg-launch-1" || summary.Activities[1].JobHandle != "job:one" || summary.Activities[1].ExecutionCount != 1 {
		t.Fatalf("first background launch = %+v", summary.Activities[1])
	}
	if summary.Activities[2].ID != "bg-launch-2" || summary.Activities[2].JobHandle != "job:two" || summary.Activities[2].ExecutionCount != 1 {
		t.Fatalf("second background launch = %+v", summary.Activities[2])
	}
}

func TestActivityPageCoversFoldedRoots(t *testing.T) {
	f := newProgramReceiptFixture(t)
	child := f.child(t)
	f.start(t, child)
	id := child.Invocation().Identity.ExecutionID
	_, err := f.database.ExecContext(t.Context(), `UPDATE invocation_program_executions SET state='completed',status_code=0,effect_certainty='none' WHERE id=?`, id)
	testutil.FailErr(t, "settle representative", err)
	// A second same-phase root folds into the first activity's row.
	_, err = f.database.ExecContext(t.Context(), `INSERT INTO invocation_program_executions (id,program_id,node_id,ordinal,parent_execution_id,actor_id,scope_json,operation_id,definition_digest,arguments_representation,arguments_digest,arguments_ref,reviewed_arguments_ref,canonical,state,owner,lifecycle,native_command,effect_mode,effect_classes_json,started_at,status_code,effect_certainty)
 SELECT 'folded-root',program_id,'untaken-node',2,parent_execution_id,actor_id,scope_json,'grep',definition_digest,arguments_representation,arguments_digest,arguments_ref,reviewed_arguments_ref,canonical,'completed',owner,lifecycle,'grep',effect_mode,effect_classes_json,started_at,0,'none'
 FROM invocation_program_executions WHERE id=?`, id)
	testutil.FailErr(t, "record folded root", err)
	summary, err := f.recorder.ActivitySummary(t.Context(), f.session, f.program)
	testutil.FailErr(t, "read folded activity summary", err)
	if len(summary.Activities) != 1 || summary.Activities[0].ID != id || summary.Activities[0].Phase != "inspect" || len(summary.Activities[0].ExecutionIDs) != 2 {
		t.Fatalf("folded summary: %+v", summary.Activities)
	}
	page, err := f.recorder.ReadProgramActivityPage(t.Context(), f.session, f.program, id, "", 10)
	testutil.FailErr(t, "read folded activity page", err)
	if len(page.Executions) != 2 || page.Executions[0].ID != id || page.Executions[1].ID != "folded-root" {
		t.Fatalf("folded paging: %+v", page.Executions)
	}
	foldedPage, err := f.recorder.ReadProgramActivityPage(t.Context(), f.session, f.program, "folded-root", "", 10)
	testutil.FailErr(t, "read folded member activity page", err)
	if len(foldedPage.Executions) != 2 || foldedPage.Executions[0].ID != id || foldedPage.Executions[1].ID != "folded-root" {
		t.Fatalf("folded member paging: %+v", foldedPage.Executions)
	}
	if _, err := f.recorder.ReadProgramActivityPage(t.Context(), f.session, f.program, "unknown-activity", "", 10); !errors.Is(err, invocation.ErrProgramNotFound) {
		t.Fatalf("unknown activity err = %v, want ErrProgramNotFound", err)
	}
}

func TestFoldedActivityAliasStaysScopedToOwningActivity(t *testing.T) {
	f := newProgramReceiptFixture(t)
	child := f.child(t)
	f.start(t, child)
	id := child.Invocation().Identity.ExecutionID
	_, err := f.database.ExecContext(t.Context(), `UPDATE invocation_program_executions SET state='completed',status_code=0,effect_certainty='none' WHERE id=?`, id)
	testutil.FailErr(t, "settle representative", err)
	foldedID := uuid.NewString()
	_, err = f.database.ExecContext(t.Context(), `INSERT INTO invocation_program_executions (id,program_id,node_id,ordinal,parent_execution_id,actor_id,scope_json,operation_id,definition_digest,arguments_representation,arguments_digest,arguments_ref,reviewed_arguments_ref,canonical,state,owner,lifecycle,native_command,effect_mode,effect_classes_json,started_at,status_code,effect_certainty)
 SELECT ?,program_id,'untaken-node',2,parent_execution_id,actor_id,scope_json,'grep',definition_digest,arguments_representation,arguments_digest,arguments_ref,reviewed_arguments_ref,canonical,'completed',owner,lifecycle,'grep',effect_mode,effect_classes_json,started_at,0,'none'
 FROM invocation_program_executions WHERE id=?`, foldedID, id)
	testutil.FailErr(t, "record folded support execution", err)

	sibling := f.childFor(t, "write")
	f.start(t, sibling)
	siblingID := sibling.Invocation().Identity.ExecutionID
	writeOutcome := toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectCompleted}
	testutil.FailErr(t, "settle sibling write", f.recorder.SettleChild(t.Context(), siblingID, toolcontract.ProgramChildSettlement{Result: writeOutcome, OwnerInvoked: true, DetailReference: "output:write"}))

	summary, err := f.recorder.ActivitySummary(t.Context(), f.session, f.program)
	testutil.FailErr(t, "read activity summary", err)
	if len(summary.Activities) != 2 || summary.Activities[0].ID != id || len(summary.Activities[0].ExecutionIDs) != 2 || summary.Activities[1].ID != siblingID {
		t.Fatalf("unexpected activities: %+v", summary.Activities)
	}

	otherProgram := programReceiptFixtureOn(t, f.database, f.session, "other-program-call", map[string]any{"command": "${op} arg"})
	otherChild := otherProgram.child(t)
	otherProgram.start(t, otherChild)
	otherID := otherChild.Invocation().Identity.ExecutionID

	otherSession := "session-2"
	testdbseed.InsertSession(t, f.database, otherSession, testdbseed.DefaultProjectID)
	foreignProgram := programReceiptFixtureOn(t, f.database, otherSession, "foreign-session-call", map[string]any{"command": "${op} arg"})
	foreignChild := foreignProgram.child(t)
	foreignProgram.start(t, foreignChild)
	foreignID := foreignChild.Invocation().Identity.ExecutionID

	exactPage, err := f.recorder.ReadProgramActivityPage(t.Context(), f.session, f.program, id, "", 10)
	testutil.FailErr(t, "read exact activity page", err)
	if len(exactPage.Executions) != 2 || exactPage.Executions[0].ID != id || exactPage.Executions[1].ID != foldedID {
		t.Fatalf("exact page selected wrong executions: %+v", exactPage.Executions)
	}

	// Folded support ID converges on the owning projected activity without selecting siblings.
	page1, err := f.recorder.ReadProgramActivityPage(t.Context(), f.session, f.program, foldedID, "", 1)
	testutil.FailErr(t, "read first page via folded alias", err)
	if len(page1.Executions) != 1 || page1.Executions[0].ID != id || page1.ExecutionsOmitted != 1 || page1.NextCursor == "" {
		t.Fatalf("folded page 1 = %+v", page1)
	}
	page2, err := f.recorder.ReadProgramActivityPage(t.Context(), f.session, f.program, foldedID, page1.NextCursor, 1)
	testutil.FailErr(t, "read second page via folded alias", err)
	if len(page2.Executions) != 1 || page2.Executions[0].ID != foldedID || page2.ExecutionsOmitted != 0 {
		t.Fatalf("folded page 2 = %+v", page2)
	}
	if _, err := f.recorder.ReadProgramActivityPage(t.Context(), f.session, f.program, siblingID, page1.NextCursor, 1); err == nil {
		t.Fatal("folded alias cursor crossed into sibling activity")
	}

	// Document scope using folded support ID resolves the owning projected activity and excludes siblings.
	scopes, err := invocation.ParseReceiptScopes([]string{f.program + ":" + foldedID})
	testutil.FailErr(t, "parse folded document scope", err)
	doc := readReceipt(t, f, scopes, 0, 64)
	records := decodeReceiptRows(t, doc.Rows)
	if len(records) != 1+2+2 || records[0].Type != "program" || records[0].Activity == nil || records[0].Activity.ID != id || records[0].ExecutionCount != 2 {
		t.Fatalf("folded document header = %+v (rows=%d)", records[0], len(records))
	}
	if records[1].Execution.ID != id || records[2].Execution.ID != foldedID || records[3].Type != "node" {
		t.Fatalf("folded document rows included unexpected executions: %+v", records[1:4])
	}

	// Unknown, cross-program, and cross-session IDs fail with ErrProgramNotFound.
	unknownID := uuid.NewString()
	for _, tc := range []struct {
		name, session, activityID string
	}{
		{"unknown", f.session, unknownID},
		{"cross-program same session", f.session, otherID},
		{"cross-session foreign execution", f.session, foreignID},
		{"cross-session folded alias", otherSession, foldedID},
	} {
		if _, err := f.recorder.ReadProgramActivityPage(t.Context(), tc.session, f.program, tc.activityID, "", 10); !errors.Is(err, invocation.ErrProgramNotFound) {
			t.Fatalf("page(%s) err = %v, want ErrProgramNotFound", tc.name, err)
		}
		if _, err := f.recorder.ReadReceiptDocument(t.Context(), tc.session, []invocation.ReceiptScope{{ProgramID: f.program, ActivityID: tc.activityID}}, "", 0, 64); !errors.Is(err, invocation.ErrProgramNotFound) {
			t.Fatalf("document(%s) err = %v, want ErrProgramNotFound", tc.name, err)
		}
	}
}

func TestEmptyProgramActivityTracksSettlementAndDeclaredRunRule(t *testing.T) {
	f := newProgramReceiptFixture(t)
	before, err := f.recorder.ActivitySummary(t.Context(), f.session, f.program)
	testutil.FailErr(t, "read unsettled activity", err)
	if len(before.Activities) != 0 {
		t.Fatalf("unsettled program invented an activity: %+v", before.Activities)
	}
	status := 0
	testutil.FailErr(t, "settle empty program", f.recorder.SettleProgram(t.Context(), f.program, toolcontract.ProgramSettlement{State: "completed", Status: &status, DetailReference: "output:program"}))
	after, err := f.recorder.ActivitySummary(t.Context(), f.session, f.program)
	testutil.FailErr(t, "read settled activity", err)
	if len(after.Activities) != 1 {
		t.Fatalf("settled activities = %+v", after.Activities)
	}
	manifest, err := nativemanifest.Load()
	testutil.FailErr(t, "load command activity defaults", err)
	want, ok := manifest.CommandActivity.Defaults[nativemanifest.ActivityDefaultRun]
	row := after.Activities[0]
	if !ok || row.ID != f.program || row.Group != want.Group || row.Label != want.Label || row.Phase != want.Phase || row.HeadlineTier != want.HeadlineTier {
		t.Fatalf("settled activity = %+v, want default run %+v", row, want)
	}
}

func TestReceiptRevisionTracksScopedActivityDisplayChange(t *testing.T) {
	f := newProgramReceiptFixture(t)
	label := "app"
	f.recorder.SetRoots(func(context.Context, string) ([]projectroot.RootRef, string) {
		return []projectroot.RootRef{
			{ID: "root-primary", Label: "main", Path: "/workspace/main", IsPrimary: true},
			{ID: "root-app", Label: label, Path: "/workspace/app"},
		}, "root-primary"
	})

	contract, ok := toolcontract.Lookup("read")
	if !ok {
		t.Fatal("read contract missing")
	}
	definition, err := toolcontract.ToolOperation("read", json.RawMessage(`{"type":"object"}`), contract)
	testutil.FailErr(t, "freeze read operation", err)
	in := toolcontract.OperationInvocation{
		Kind:          toolcontract.ProgramChildInvocation,
		Identity:      toolcontract.ExecutionIdentity{ProgramID: f.program, NodeID: "cat-node", ExecutionID: uuid.NewString(), ParentExecutionID: f.root},
		ActorID:       "fixture-person",
		SessionID:     f.session,
		Scope:         toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope},
		SourceUnitID:  "submitted",
		Span:          f.span,
		CatalogDigest: toolcontract.LanguageCatalogDigest(),
	}
	args := map[string]any{"path": "/workspace/app/src/a.go"}
	expanded, releaseExpanded, err := toolcontract.NewReviewedOperationInputs(t.Context(), progressMemory(t), args)
	testutil.FailErr(t, "freeze expanded read inputs", err)
	defer releaseExpanded()
	testutil.FailErr(t, "prepare read child", f.recorder.PrepareChild(t.Context(), toolcontract.ProgramChildStart{
		ParentReceiptID:    f.parent,
		Invocation:         in,
		Definition:         definition,
		ArgumentsReference: "output:read-expanded",
		ExpandedInputs:     expanded,
		Canonical:          "cat /workspace/app/src/a.go",
	}))
	command := definition.Facts().Commands[0]
	for _, attached := range definition.Facts().Commands {
		if attached.Name == "cat" {
			command = attached
		}
	}
	bound, err := toolcontract.BindOperation(definition, in, command.Name, command.Effects[0].Mode, nil)
	testutil.FailErr(t, "bind read operation", err)
	review, releaseReview, err := toolcontract.NewReviewedOperationInputs(t.Context(), progressMemory(t), args)
	testutil.FailErr(t, "freeze reviewed read inputs", err)
	defer releaseReview()
	observer := invocation.ProgramAdmissionRecorder{Recorder: f.recorder, Inputs: f.capture(t)}
	testutil.FailErr(t, "start read child", observer.BeforeNativeOwner(t.Context(), bound, f.call, review))

	activityID := in.Identity.ExecutionID
	scoped := []invocation.ReceiptScope{{ProgramID: f.program, ActivityID: activityID}}
	whole := []invocation.ReceiptScope{{ProgramID: f.program}}

	before := readReceipt(t, f, scoped, 0, 1)
	beforeRecords := decodeReceiptRows(t, before.Rows)
	if len(beforeRecords) != 1 || beforeRecords[0].Activity == nil || beforeRecords[0].Activity.Subject != "@app/src/a.go" {
		t.Fatalf("scoped header before rename = %+v", beforeRecords)
	}
	wholeBefore := readReceipt(t, f, whole, 0, 1)

	// Unchanged display keeps the revision stable for pinned read and search.
	same, err := f.recorder.ReadReceiptDocument(t.Context(), f.session, scoped, before.Revision, 0, 1)
	testutil.FailErr(t, "pinned read before rename", err)
	if same.Revision != before.Revision {
		t.Fatalf("revision changed without display change: %s != %s", same.Revision, before.Revision)
	}
	searchBefore, err := f.recorder.SearchReceiptDocument(t.Context(), f.session, scoped, invocation.ReceiptSearch{Revision: before.Revision, Query: "@app/src/a.go", CaseSensitive: true, Limit: 10})
	testutil.FailErr(t, "pinned search before rename", err)
	// The header names the subject itself and again in its step.
	if len(searchBefore.Matches) != 2 || searchBefore.Matches[0].Row != 0 || searchBefore.Matches[1].Row != 0 {
		t.Fatalf("search matches before rename = %+v", searchBefore.Matches)
	}

	// Renaming the inactive attached root changes the rendered activity header without touching the ledger.
	label = "code"

	after := readReceipt(t, f, scoped, 0, 1)
	afterRecords := decodeReceiptRows(t, after.Rows)
	if len(afterRecords) != 1 || afterRecords[0].Activity == nil || afterRecords[0].Activity.Subject != "@code/src/a.go" {
		t.Fatalf("scoped header after rename = %+v", afterRecords)
	}
	if after.Revision == before.Revision {
		t.Fatalf("scoped revision unchanged after root rename: %s", after.Revision)
	}
	if _, err := f.recorder.ReadReceiptDocument(t.Context(), f.session, scoped, before.Revision, 0, 1); !errors.Is(err, invocation.ErrReceiptChanged) {
		t.Fatalf("pinned read with stale revision err = %v, want ErrReceiptChanged", err)
	}
	if _, err := f.recorder.SearchReceiptDocument(t.Context(), f.session, scoped, invocation.ReceiptSearch{Revision: before.Revision, Query: "@app/src/a.go", CaseSensitive: true, Limit: 10}); !errors.Is(err, invocation.ErrReceiptChanged) {
		t.Fatalf("pinned search with stale revision err = %v, want ErrReceiptChanged", err)
	}
	searchAfter, err := f.recorder.SearchReceiptDocument(t.Context(), f.session, scoped, invocation.ReceiptSearch{Revision: after.Revision, Query: "@code/src/a.go", CaseSensitive: true, Limit: 10})
	testutil.FailErr(t, "pinned search after rename", err)
	if len(searchAfter.Matches) != 2 || searchAfter.Matches[0].Row != 0 || searchAfter.Matches[1].Row != 0 {
		t.Fatalf("search matches after rename = %+v", searchAfter.Matches)
	}

	// Whole-program scope renders no activity header, so its revision stays unchanged.
	wholeAfter, err := f.recorder.ReadReceiptDocument(t.Context(), f.session, whole, wholeBefore.Revision, 0, 1)
	testutil.FailErr(t, "whole-program pinned read after rename", err)
	if wholeAfter.Revision != wholeBefore.Revision {
		t.Fatalf("whole-program revision changed after root rename: %s != %s", wholeAfter.Revision, wholeBefore.Revision)
	}
}

func TestActivitySummaryRecoveryRequiresCompleteUtilityExit(t *testing.T) {
	cases := []struct {
		name       string
		complete   bool
		wantFailed int
		wantState  wire.CommandActivityState
	}{
		{
			name:       "incomplete nonzero foreground exit remains failed",
			complete:   false,
			wantFailed: 1,
			wantState:  wire.CommandActivityStateFailed,
		},
		{
			name:       "complete nonzero foreground exit recovers under succeeded parent",
			complete:   true,
			wantFailed: 0,
			wantState:  wire.CommandActivityStateCompleted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newProgramReceiptFixture(t)
			child := f.child(t)
			f.start(t, child)
			result := toolcontract.ProducerResult{
				Status:          2,
				Terminal:        toolcontract.ProducerFailed,
				Complete:        tc.complete,
				EffectCertainty: toolcontract.EffectNone,
			}
			testutil.FailErr(t, "settle foreground child", f.recorder.SettleChild(t.Context(), child.Invocation().Identity.ExecutionID, toolcontract.ProgramChildSettlement{
				Result:          result,
				OwnerInvoked:    true,
				DetailReference: "output:exit",
			}))
			status := 0
			testutil.FailErr(t, "settle succeeded parent program", f.recorder.SettleProgram(t.Context(), f.program, toolcontract.ProgramSettlement{
				State:           wire.CommandProgramStateCompleted,
				Status:          &status,
				DetailReference: "output:program",
			}))
			summary, err := f.recorder.ActivitySummary(t.Context(), f.session, f.program)
			testutil.FailErr(t, "read activity summary", err)
			if len(summary.Activities) != 1 {
				t.Fatalf("activities = %+v, want 1", summary.Activities)
			}
			got := summary.Activities[0]
			if got.FailedCount != tc.wantFailed || got.State != tc.wantState {
				t.Fatalf("complete=%v activity = %+v, want FailedCount=%d State=%s", tc.complete, got, tc.wantFailed, tc.wantState)
			}
		})
	}
}
