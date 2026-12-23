package database

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/closeoutevidence"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// The command receipt proves the displayed row, not the source it describes.
// Load the committed ledger so this covers the actual citation boundary.
func checkQueryCitations(t *testing.T, f *databaseFixture) {
	t.Helper()
	ctx := t.Context()
	before := len(f.Delivered())
	raw, err := f.Call(t, ctx, `sqlite3 "$db/root.db" "SELECT name,path,line FROM definitions WHERE name='Caller'"`)
	testutil.FailErr(t, "run citation query", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode displayed receipt", json.Unmarshal([]byte(raw), &result))
	const row = "Caller|source.go|2"
	if result.Status != 0 || result.Stdout != row+"\n" || len(f.Delivered()) != before {
		t.Fatalf("unexpected source or query output: %+v", result)
	}
	page, err := f.Recorder.ReadProgramPage(ctx, f.Session, result.ProgramID, "", 20)
	testutil.FailErr(t, "load durable command receipt", err)
	sessions := store.NewSQL(f.Database)
	sessions.SetDataDir(t.TempDir())
	handle, err := sessions.Evidence.CommitProgramObservation(ctx, f.Session, "command", &page.Program, raw)
	testutil.FailErr(t, "commit shown command outcome", err)
	// Exercise mixtures in a single session. A zero count is a shown value,
	// a clipped query cannot substantiate an omitted row, and a printed
	// source line has no more source authority than an ordinary scalar.
	const literal = "func Caller(){ Callee() }"
	var handles []string
	for _, sample := range []struct {
		sql    string
		status int
		shown  string
	}{
		{"SELECT 'absent definitions',count(*) FROM definitions WHERE name='Absent'", 0, "absent definitions|0"},
		{"SELECT '" + literal + "'", 0, literal},
		{".mode column\n.headers off\nWITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<12000) SELECT CASE i WHEN 1 THEN 'shown-marker' WHEN 12000 THEN 'omitted-marker' ELSE '' END FROM c", 3, "shown-marker"},
	} {
		raw, err := f.Call(t, ctx, `sqlite3 "$db/root.db" "`+sample.sql+`"`)
		testutil.FailErr(t, "mixed citation command", err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "mixed receipt", json.Unmarshal([]byte(raw), &out))
		if out.Status != sample.status || strings.TrimSpace(out.Stdout) != sample.shown || len(f.Delivered()) != before || out.UncertainEffects != 0 || out.CompletedEffects != 0 {
			t.Fatalf("mixed receipt %s status=%d stdout=%d bytes delivered=%d", out.ProgramID, out.Status, len(out.Stdout), len(f.Delivered())-before)
		}
		if out.Status == 3 {
			// Status 3 reaches the model with the pack's meaning of its fields.
			meaning, err := guidance.RenderGuidance(ctx, "enrich/sqlite3-incomplete", map[string]any{"incomplete_evidence": false, "truncated_output": true, "unresolved_calls": int64(0)})
			testutil.FailErr(t, "render status 3 meaning", err)
			if meaning == "" || !strings.Contains(out.Stderr, "truncated_output=true\n"+meaning+"\n") {
				t.Fatalf("status 3 delivered without its meaning: %q", out.Stderr)
			}
		}
		receipt, err := f.Recorder.ReadProgramPage(ctx, f.Session, out.ProgramID, "", 20)
		testutil.FailErr(t, "load mixed receipt", err)
		if receipt.Program.StatusCode == nil || *receipt.Program.StatusCode != out.Status {
			t.Fatal("lost recorded status", out.ProgramID)
		}
		id, err := sessions.Evidence.CommitProgramObservation(ctx, f.Session, "command", &receipt.Program, raw)
		testutil.FailErr(t, "retain mixed receipt", err)
		handles = append(handles, id)
	}
	ledger, err := sessions.Evidence.LoadLedger(ctx, f.Session)
	testutil.FailErr(t, "load delivered evidence", err)
	roots := evidence.CitationRoots{ProjectDir: f.Dir}
	if !strings.HasPrefix(handle, "command#") || ledger.Handles[handle].SourceDelivery != nil || len(ledger.ByPath["source.go"]) != 0 {
		t.Fatalf("query minted unexpected authority for handle %s", handle)
	}
	for _, probe := range []struct {
		id    string
		claim evidence.Triple
		match bool
	}{
		{handles[0], evidence.Triple{Excerpt: "absent definitions|0"}, true},
		{handles[0], evidence.Triple{Excerpt: "0"}, false},
		{handles[1], evidence.Triple{Excerpt: literal}, true},
		{handles[1], evidence.Triple{Path: "source.go", Line: 2, Excerpt: literal}, false},
		{handles[2], evidence.Triple{Excerpt: "shown-marker"}, true},
		{handles[2], evidence.Triple{Excerpt: "omitted-marker"}, false},
		{handles[2], evidence.Triple{Excerpt: row}, false},
	} {
		got := evidence.ResolveObservation(roots, ledger, probe.id, probe.claim)
		if (got.Verdict == evidence.VerdictMatched) != probe.match || ledger.Handles[probe.id].SourceDelivery != nil {
			t.Fatalf("unexpected citation authority %+v %+v", probe, got)
		}
	}
	sess, err := sessions.Sessions.Get(ctx, f.Session)
	testutil.FailErr(t, "load live coordinator session", err)
	route := surface.ResolveTurnProfile(api.CoordinatorRunContext{}, sess, nil)
	if route.SessionMode != api.SessionModeAsk || !surface.SurfaceDeliversReport(route.SurfaceID) {
		t.Fatalf("missing Ask reporting surface %s", route.SurfaceID)
	}
	reader := closeoutevidence.New(sessions.Sessions, sessions.Evidence)
	evaluate := func(id string) guard.CloseoutGroundingVerdict {
		t.Helper()
		draft := guidance.ParseCloseoutDraft("Report ["+id+"]", guidance.DraftParseOptions(roots, ledger))
		verdict, err := guard.EvaluateCoordinatorCloseoutGrounding(ctx, reader, sess, nil, route.SurfaceID, draft, roots)
		testutil.FailErr(t, "evaluate Ask closeout", err)
		return verdict
	}
	for _, id := range append(handles, handle) {
		verdict := evaluate(id)
		resolution := verdict.Resolved
		if verdict.Code != "" || verdict.Grounding == nil || !verdict.Grounding.Traced || len(resolution.Issues) != 0 || len(resolution.Occurrences) != 1 || resolution.Occurrences[0].Outcome != guidance.CitationGrounded || resolution.Occurrences[0].Resolution.Verdict != evidence.VerdictTraced {
			t.Fatalf("lost historical command trace %s: %+v", id, verdict)
		}
	}
	for _, id := range []string{handle + ":2-3", "command#999999"} {
		verdict := evaluate(id)
		if verdict.Code == "" || !(verdict.CitationUnverifiable || len(verdict.UnobservedHandles) > 0) {
			t.Fatalf("accepted absent or line-qualified command trace %s: %+v", id, verdict)
		}
	}
	// A bare citation traces the receipt. A quoted excerpt must have
	// reached stdout or stderr, even when the envelope has a status field.
	trace := evidence.ResolveObservation(roots, ledger, handle, evidence.Triple{})
	if page.Program.StatusCode == nil || *page.Program.StatusCode != result.Status || trace.Verdict != evidence.VerdictTraced {
		t.Fatalf("missing durable execution status or bare receipt %+v", trace)
	}
	for _, claim := range []struct {
		triple   evidence.Triple
		accepted bool
	}{
		{evidence.Triple{Excerpt: row}, true},
		{evidence.Triple{Excerpt: "status_code: 0"}, false},
		{evidence.Triple{Excerpt: "Callee|source.go|2"}, false},
		{evidence.Triple{Excerpt: "status_code: 7"}, false},
		{evidence.Triple{Path: "source.go", Line: 2, Excerpt: row}, false},
		{evidence.Triple{Path: "source.go", Line: 2, Excerpt: "func Caller(){ Callee() }"}, false},
	} {
		resolution := evidence.ResolveObservation(roots, ledger, handle, claim.triple)
		if claim.accepted && resolution.Verdict != evidence.VerdictMatched || !claim.accepted && resolution.Verdict != evidence.VerdictUnverifiable {
			t.Fatalf("receipt=%s claim=%+v verdict=%+v", handle, claim, resolution)
		}
	}
	t.Logf("program=%s observation=%s displayed=%q new_source_reads=%d", result.ProgramID, handle, result.Stdout, len(f.Delivered())-before)
	checkStaleAndAmbiguousCitations(t, f, sessions, roots, handle, row)
}

// A receipt keeps attributing the bytes it displayed after the source moves
// on, and an excerpt shared by two receipts is attributed by its full row.
func checkStaleAndAmbiguousCitations(t *testing.T, f *databaseFixture, sessions *store.Repositories, roots evidence.CitationRoots, stale, staleRow string) {
	t.Helper()
	ctx := t.Context()
	commit := func(sql string, status int) (string, string) {
		t.Helper()
		raw, err := f.Call(t, ctx, `sqlite3 "$db/root.db" "`+sql+`"`)
		testutil.FailErr(t, "citation control command", err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "citation control receipt", json.Unmarshal([]byte(raw), &out))
		if out.Status != status || out.CompletedEffects != 0 {
			t.Fatalf("citation control %q: %+v", sql, out)
		}
		page, err := f.Recorder.ReadProgramPage(ctx, f.Session, out.ProgramID, "", 20)
		testutil.FailErr(t, "load control receipt", err)
		id, err := sessions.Evidence.CommitProgramObservation(ctx, f.Session, "command", &page.Program, raw)
		testutil.FailErr(t, "retain control receipt", err)
		return id, strings.TrimSpace(out.Stdout)
	}
	source := filepath.Join(f.Dir, "source.go")
	original, err := os.ReadFile(source)
	testutil.FailErr(t, "read citation source", err)
	testutil.FailErr(t, "move the cited definition", os.WriteFile(source, append([]byte("// moved\n"), original...), 0600))
	current, currentRow := commit("SELECT name,path,line FROM definitions WHERE name='Caller'", 0)
	testutil.FailErr(t, "restore citation source", os.WriteFile(source, original, 0600))
	if currentRow == staleRow {
		t.Fatalf("source change did not change the displayed row %q", currentRow)
	}
	first, firstRow := commit("SELECT 'shared-marker',1", 0)
	second, secondRow := commit("SELECT 'shared-marker',2", 0)
	ledger, err := sessions.Evidence.LoadLedger(ctx, f.Session)
	testutil.FailErr(t, "reload delivered evidence", err)
	for _, probe := range []struct {
		id      string
		excerpt string
		match   bool
	}{
		{stale, staleRow, true},
		{stale, currentRow, false},
		{current, currentRow, true},
		{current, staleRow, false},
		{first, "shared-marker", true},
		{second, "shared-marker", true},
		{first, firstRow, true},
		{first, secondRow, false},
		{second, secondRow, true},
		{second, firstRow, false},
	} {
		got := evidence.ResolveObservation(roots, ledger, probe.id, evidence.Triple{Excerpt: probe.excerpt})
		if (got.Verdict == evidence.VerdictMatched) != probe.match || ledger.Handles[probe.id].SourceDelivery != nil {
			t.Fatalf("wrong attribution %+v: %+v", probe, got)
		}
	}
	if len(ledger.ByPath["source.go"]) != 0 {
		t.Fatal("a command receipt minted source authority")
	}
	for _, id := range []string{stale, current} {
		if got := evidence.ResolveObservation(roots, ledger, id, evidence.Triple{Path: "source.go", Line: 3, Excerpt: currentRow}); got.Verdict == evidence.VerdictMatched {
			t.Fatalf("receipt %s conferred line authority: %+v", id, got)
		}
	}
}

type pipelineRecordsBroker struct {
	readers *recordrelations.Readers
}

func (b pipelineRecordsBroker) Open(_ context.Context, _ string, _ bool) (*shell.Lease, error) {
	ok := func(context.Context) error { return nil }
	auth := func(context.Context, string) error { return nil }
	return &shell.Lease{
		RootID:        "records",
		New:           true,
		Memory:        true,
		ReadOnly:      true,
		Records:       true,
		RecordReaders: b.readers,
		Authorize:     auth,
		Validate:      ok,
		Close:         func() error { return nil },
	}, nil
}

func (b pipelineRecordsBroker) Guard(_ context.Context, _ []string, publish func() error) error {
	return publish()
}

func wireRecordsSQLiteFixture(t *testing.T, readers *recordrelations.Readers) *programtest.Fixture {
	t.Helper()
	f, _, _, _ := recordsFixture(t, nil)
	evidence.ClearUncreditedRecords(f.Session)
	t.Cleanup(func() { evidence.ClearUncreditedRecords(f.Session) })

	baseOwners := f.Runtime.Owners
	f.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, spill tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := baseOwners(tc, paths, memory, spill)
		if err != nil {
			return owners, err
		}
		owners.Natives["sqlite3"] = command.NativeOperation{
			Tool:        "sqlite3",
			ClosedForms: true,
			SelectMode:  func(context.Context, commandprogram.Fields) (string, bool) { return "query", true },
			Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
				args := req.Argv.Values()[1:]
				return command.NativePrepared{
					Mode: "query",
					Invoke: func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
						sink, pipe := tools.RecordSinkFromContext(ctx)
						out := &databaseOutput{
							sink: streams.Output,
							onRecordPin: func(pin toolcontract.SourcePin) {
								recordEmittedPin(tc.Effects.Out, pin, sink, pipe, recordrelations.RecordsDatabase, "$db/records.db", "")
							},
						}
						res, err := shell.Run(ctx, shell.Invocation{
							Args:        args,
							Stdin:       streams.Input,
							Stdout:      out,
							Stderr:      io.Discard,
							Broker:      pipelineRecordsBroker{readers: readers},
							Budget:      projectpaths.DatabaseBudget{Memory: memory},
							OperationID: req.Invocation.Identity.ExecutionID,
						})
						for _, u := range res.UncreditedRecordReads {
							tc.Effects.Out.AddUncreditedRecordRead(tools.UncreditedRecordRead{
								Relation:     u.Relation,
								EvidenceKind: u.EvidenceKind,
								Reason:       u.Reason,
								DirectQuery:  u.DirectQuery,
							})
						}
						if err != nil {
							if witness := out.closure(err); witness != nil {
								return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, witness
							}
							return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, err
						}
						return toolcontract.ProducerResult{Status: res.Status, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.NoEffect}, nil
					},
				}, nil
			},
		}
		return owners, nil
	}
	return f
}

func runRecordsCommand(t *testing.T, f *programtest.Fixture, script string) (command.ProgramOutcome, []evidence.Record) {
	t.Helper()
	before := len(f.Delivered())
	raw, err := f.Call(t, t.Context(), script)
	testutil.FailErr(t, "call "+script, err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &out))
	if out.Status != 0 {
		t.Fatalf("%s: status=%d stderr=%q", script, out.Status, out.Stderr)
	}
	all := f.Delivered()
	return out, all[before:]
}

type teeSourceObserver struct {
	primary interface {
		CommitDeliveredSource(context.Context, string, evidence.DeliveredSourceObservation) (string, error)
	}
	secondary interface {
		CommitDeliveredSource(context.Context, string, evidence.DeliveredSourceObservation) (string, error)
	}
}

func (o teeSourceObserver) CommitDeliveredSource(ctx context.Context, sessionID string, obs evidence.DeliveredSourceObservation) (string, error) {
	handle, err := o.primary.CommitDeliveredSource(ctx, sessionID, obs)
	if err != nil {
		return "", err
	}
	if o.secondary != nil {
		_, _ = o.secondary.CommitDeliveredSource(ctx, sessionID, obs)
	}
	return handle, nil
}

func TestRecordDeliveryCreditAndCitationGrounding(t *testing.T) {
	readers := &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "first line\nsecond line"},
			}, nil, nil
		},
		SourceChanges: func(context.Context, recordrelations.Request) ([]recordrelations.SourceChangesRow, []recordrelations.Incomplete, error) {
			rootID := "root-1"
			return []recordrelations.SourceChangesRow{
				{Ordinal: 7, RootId: &rootID, Path: "src/a.go", Actor: "coordinator", EffectKind: "edit", Timestamp: "2026-12-20T00:00:00Z"},
			}, nil, nil
		},
		ScanFindings: func(context.Context, recordrelations.Request) ([]recordrelations.ScanFindingsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ScanFindingsRow{
				{ScanId: "scan-1", Fingerprint: "fp-1", Scanner: "gosec", Kind: "static", RuleId: "G101", Severity: "high", State: "open", Summary: "hardcoded check"},
			}, nil, nil
		},
	}
	f := wireRecordsSQLiteFixture(t, readers)
	ctx := t.Context()
	sessions := store.NewSQL(f.Database)
	sessions.SetDataDir(t.TempDir())
	f.Runtime.SourceObserver = teeSourceObserver{primary: sessions.Evidence, secondary: f.Runtime.SourceObserver}

	// Exercise direct sqlite3 commands across all three catalog evidence kinds
	// (including a multiline recall row) through commit, ledger, and grounding.
	cases := []struct {
		name       string
		sql        string
		wantKind   string
		wantSource string
		wantBody   string
	}{
		{"messages_multiline", `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages"`, "recall", "record:messages/m1", "first line"},
		{"source_changes", `sqlite3 -readonly "$db/records.db" "SELECT ordinal, path FROM source_changes"`, "provenance", "record:source_changes/7", "7|src/a.go"},
		{"scan_findings", `sqlite3 -readonly "$db/records.db" "SELECT scan_id, fingerprint, rule_id, summary FROM scan_findings"`, "scan", "record:scan_findings/scan-1/fp-1", "G101"},
	}
	for _, tc := range cases {
		_, del := runRecordsCommand(t, f, tc.sql)
		if len(del) != 1 || del[0].Kind != tc.wantKind || del[0].SourceDelivery == nil || del[0].SourceDelivery.Source.SourceID != tc.wantSource {
			t.Fatalf("%s: deliveries=%+v want 1 %s/%s", tc.name, del, tc.wantKind, tc.wantSource)
		}
	}

	// Multiline row survives intact across supported output modes, while a
	// partial-line cut via head -n 1 earns zero credit and records "cut".
	for _, flag := range []string{"-csv", "-column", "-line", "-json"} {
		_, del := runRecordsCommand(t, f, `sqlite3 -readonly `+flag+` "$db/records.db" "SELECT message_id, body FROM messages"`)
		if len(del) != 1 || del[0].SourceDelivery == nil || del[0].SourceDelivery.Source.SourceID != "record:messages/m1" {
			t.Fatalf("multiline mode %s: deliveries=%+v want record:messages/m1", flag, del)
		}
	}
	evidence.ClearUncreditedRecords(f.Session)
	cutOut, cutDel := runRecordsCommand(t, f, `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages" | head -n 1`)
	if len(cutDel) != 0 {
		t.Fatalf("partial multiline row unexpectedly earned credit: %+v", cutDel)
	}
	evidence.BindUncreditedCommandHandle(f.Session, cutOut.ProgramID, "command#1")
	if res, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(string, string) bool { return true }); !ok || res.Reason != "cut" {
		t.Fatalf("partial multiline cut provenance = %+v ok=%v, want cut", res, ok)
	}
	if res, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"record:messages/m1"}, func(string, string) bool { return true }); !ok || res.Reason != "cut" {
		t.Fatalf("partial multiline exact pin provenance = %+v ok=%v, want cut", res, ok)
	}

	// Screened/modified delivered bytes fail ConfirmDeliveredRecord.
	sample := f.Delivered()[0].SourceDelivery
	screened := []byte("m1|first line\nsecond linX\n")
	if _, err := evidence.ConfirmDeliveredRecord("messages", "m1", "recall", sample.Source, screened, toolcontract.StreamSourceMapping{
		Source: sample.Source, SourceEndByte: sample.Source.EndByte, OutputEndByte: int64(len(screened)),
	}, "resp-screened", "del-screened"); err == nil {
		t.Fatal("screened row unexpectedly confirmed")
	}

	// Verify real committed ledger handles resolve and pass closeout grounding.
	ledger, err := sessions.Evidence.LoadLedger(ctx, f.Session)
	testutil.FailErr(t, "load ledger", err)
	roots := evidence.CitationRoots{ProjectDir: f.Dir}
	sess, err := sessions.Sessions.Get(ctx, f.Session)
	testutil.FailErr(t, "load session", err)
	route := surface.ResolveTurnProfile(api.CoordinatorRunContext{}, sess, nil)
	reader := closeoutevidence.New(sessions.Sessions, sessions.Evidence)
	for _, wantPrefix := range []string{"recall#", "provenance#", "scan#"} {
		foundHandle := ""
		for handle := range ledger.Handles {
			if strings.HasPrefix(handle, wantPrefix) {
				foundHandle = handle
				break
			}
		}
		if foundHandle == "" {
			t.Fatalf("ledger missing committed handle with prefix %q (have %v)", wantPrefix, ledger.Handles)
		}
		bare := evidence.ResolveObservation(roots, ledger, foundHandle, evidence.Triple{})
		if bare.Verdict != evidence.VerdictTraced {
			t.Fatalf("handle %s bare verdict=%+v want traced", foundHandle, bare)
		}
		draft := guidance.ParseCloseoutDraft("Verified ["+foundHandle+"]", guidance.DraftParseOptions(roots, ledger))
		verdict, err := guard.EvaluateCoordinatorCloseoutGrounding(ctx, reader, sess, nil, route.SurfaceID, draft, roots)
		testutil.FailErr(t, "evaluate closeout", err)
		if verdict.Code != "" || verdict.Grounding == nil || !verdict.Grounding.Traced || len(verdict.Resolved.Issues) != 0 {
			t.Fatalf("handle %s failed closeout grounding: %+v", foundHandle, verdict)
		}
	}
}

func TestRecordCreditPipelinesMatchFileReadParity(t *testing.T) {
	const row1 = "m1|first recall line\n"
	const row2 = "M2|second recall line\n"
	readers := &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "first recall line"},
				{MessageId: "M2", Ord: 2, Role: "assistant", CreatedAt: "2026-12-20T00:01:00Z", SourceSeq: 2, Body: "second recall line"},
			}, nil, nil
		},
	}
	f := wireRecordsSQLiteFixture(t, readers)
	testutil.FailErr(t, "write parity file", os.WriteFile(filepath.Join(f.Dir, "rows.txt"), []byte(row1+row2), 0o600))

	const baseSQL = `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages"`
	for _, stage := range []struct {
		name               string
		pipe               string
		wantIDs            []string
		wantFileBytes      int64
		wantUncredited     string
		wantUncreditedPins []string
		wantOmittedPins    []string
		wantCommandAmbig   bool
	}{
		{"head -n 10 preserves all rows", ` | head -n 10`, []string{"record:messages/m1", "record:messages/M2"}, int64(len(row1) + len(row2)), "", nil, nil, false},
		{"cat stdin drops credit in parity with file", ` | cat`, nil, 0, "", nil, []string{"record:messages/m1", "record:messages/M2"}, false},
		{"head keeps surviving row", ` | head -n 1`, []string{"record:messages/m1"}, int64(len(row1)), "", nil, []string{"record:messages/M2"}, false},
		{"tail keeps surviving row", ` | tail -n 1`, []string{"record:messages/M2"}, int64(len(row2)), "", nil, []string{"record:messages/m1"}, false},
		{"grep keeps matching row", ` | grep second`, []string{"record:messages/M2"}, int64(len(row2)), "", nil, []string{"record:messages/m1"}, false},
		{"sed duplicate credits once per row", ` | sed 'p'`, []string{"record:messages/m1", "record:messages/M2"}, int64(len(row1) + len(row2)), "", nil, nil, false},
		{"wc -l drops credit", ` | wc -l`, nil, 0, "", nil, []string{"record:messages/m1", "record:messages/M2"}, false},
		{"sort uniq -c drops credit", ` | sort | uniq -c`, nil, 0, "", nil, []string{"record:messages/m1", "record:messages/M2"}, false},
		{"redirect drops credit", ` > redirected.txt`, nil, 0, "cut", []string{"record:messages/m1", "record:messages/M2"}, nil, true},
	} {
		t.Run(stage.name, func(t *testing.T) {
			evidence.ClearUncreditedRecords(f.Session)
			recOut, recDel := runRecordsCommand(t, f, baseSQL+stage.pipe)
			_, fileDel := runRecordsCommand(t, f, `cat rows.txt`+stage.pipe)
			evidence.BindUncreditedCommandHandle(f.Session, recOut.ProgramID, "command#1")

			var gotIDs []string
			var recBytes int64
			for _, d := range recDel {
				if d.SourceDelivery != nil {
					gotIDs = append(gotIDs, d.SourceDelivery.Source.SourceID)
					recBytes += d.SourceDelivery.SourceEndByte - d.SourceDelivery.SourceStartByte
				}
			}
			var fileBytes int64
			for _, d := range fileDel {
				if d.SourceDelivery != nil {
					fileBytes += d.SourceDelivery.SourceEndByte - d.SourceDelivery.SourceStartByte
				}
			}
			if !slices.Equal(gotIDs, stage.wantIDs) {
				t.Fatalf("surviving record IDs=%v want %v", gotIDs, stage.wantIDs)
			}
			if stage.wantFileBytes == 0 && fileBytes != 0 {
				t.Fatalf("file pipeline bytes=%d want 0", fileBytes)
			}
			if stage.wantFileBytes > 0 && (fileBytes == 0 || recBytes != stage.wantFileBytes) {
				t.Fatalf("span parity mismatch: recordBytes=%d fileBytes=%d want=%d", recBytes, fileBytes, stage.wantFileBytes)
			}
			for _, pin := range stage.wantOmittedPins {
				if res, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{pin}, func(string, string) bool { return true }); ok {
					t.Fatalf("unproven piped pin %s unexpectedly attributed %+v", pin, res)
				}
			}
			if stage.wantUncredited != "" {
				// Kind-only recall#99 and unrelated command#999999 must never match.
				for _, unsupported := range []string{"recall#99", "command#999999"} {
					if bad, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{unsupported}, func(string, string) bool { return true }); ok {
						t.Fatalf("unsupported handle %q unexpectedly matched %+v", unsupported, bad)
					}
				}
				// Exact record pin matches each uncredited row.
				for _, pin := range stage.wantUncreditedPins {
					res, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{pin}, func(string, string) bool { return true })
					if !ok || res.Reason != stage.wantUncredited {
						t.Fatalf("exact pin %s provenance=%+v ok=%v want %s", pin, res, ok, stage.wantUncredited)
					}
				}
				// Bound command#1 resolves only when a single uncredited row remains;
				// separate uncredited rows even with the same reason are ambiguous.
				cmdRes, cmdOK := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(string, string) bool { return true })
				if stage.wantCommandAmbig {
					if cmdOK {
						t.Fatalf("command#1 should be ambiguous across multiple rows, got %+v", cmdRes)
					}
				} else if !cmdOK || cmdRes.Reason != stage.wantUncredited {
					t.Fatalf("command#1 provenance=%+v ok=%v want %s", cmdRes, cmdOK, stage.wantUncredited)
				}
			}
		})
	}

	// Header line only through head -n 1 earns nothing.
	_, headerOnly := runRecordsCommand(t, f, `sqlite3 -readonly -header "$db/records.db" "SELECT message_id, body FROM messages" | head -n 1`)
	if len(headerOnly) != 0 {
		t.Fatalf("header-only pipeline earned %d deliveries", len(headerOnly))
	}
}

func TestCitationUncreditedProvenanceAndExecutableRecovery(t *testing.T) {
	readers := &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "line one\nline two"},
			}, nil, nil
		},
	}
	f := wireRecordsSQLiteFixture(t, readers)

	readOnly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	recBoundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
		{ID: "records_profile", Tools: map[string]bool{"command": true}, CommandEffects: readOnly},
	})
	recExec := toolexecution.NewExecutor(
		toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(recBoundary), nil),
		tools.NewDefaultRegistry(),
		"records_profile",
	)
	realUnboundTable, err := recExec.Metadata.ProgramTable(t.Context(), platform.ToolFilter{ProfileID: "records_profile"})
	testutil.FailErr(t, "ProgramTable records_profile", err)

	authorizedReach := toolreach.Offered([]string{"command"}).WithProgramTable(
		realUnboundTable.WithRecordRelations(func(string, string) bool { return true }),
	)
	// Actual kind denial (RecordsReach denies SessionKind while sqlite3 remains offered).
	kindDeniedReach := toolreach.Offered([]string{"command"}).WithProgramTable(
		realUnboundTable.WithRecordRelations(func(rel, _ string) bool {
			meta, ok := recordrelations.Lookup(rel)
			return ok && meta.Kind != recordrelations.SessionKind
		}),
	)
	// Real Metadata.ProgramTable with no records authority bound fails closed.
	unboundReach := toolreach.Offered([]string{"command"}).WithProgramTable(realUnboundTable)
	unauthorizedReach := toolreach.Offered([]string{"read_file"})
	bothRoots := map[string]bool{"root-a": true, "root-b": true}
	onlyRootB := map[string]bool{"root-b": true}

	cases := []struct {
		name       string
		script     string
		wantReason string
	}{
		{"aggregated", `sqlite3 -readonly "$db/records.db" "SELECT count(*) FROM messages"`, "aggregated"},
		{"transformed", `sqlite3 -readonly "$db/records.db" "SELECT message_id, substr(body, 1, 4) FROM messages"`, "transformed"},
		{"not_identified", `sqlite3 -readonly "$db/records.db" "SELECT a.message_id, b.body FROM messages a JOIN messages b"`, "not_identified"},
		{"cut", `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages" | head -n 1`, "cut"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			evidence.ClearUncreditedRecords(f.Session)
			out, del := runRecordsCommand(t, f, tc.script)
			if len(del) != 0 {
				t.Fatalf("uncredited query unexpectedly delivered %+v", del)
			}
			evidence.BindUncreditedCommandHandle(f.Session, out.ProgramID, "command#1")

			// Authorized recipient receives structured reason + executable direct query.
			auth, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(rel, rootID string) bool {
				return authorizedReach.RecordRelation(rel, rootID, bothRoots)
			})
			if !ok || auth.Reason != tc.wantReason || auth.Relation != "messages" || auth.DirectQuery == "" {
				t.Fatalf("authorized resolution=%+v ok=%v want reason=%s with DirectQuery", auth, ok, tc.wantReason)
			}

			// Kind denial (sqlite3 still offered, SessionKind denied) omits direct query.
			kindDenied, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(rel, rootID string) bool {
				return kindDeniedReach.RecordRelation(rel, rootID, bothRoots)
			})
			if !ok || kindDenied.Reason != tc.wantReason || kindDenied.DirectQuery != "" {
				t.Fatalf("kind-denied resolution=%+v ok=%v want empty DirectQuery", kindDenied, ok)
			}

			// Unavailable record authority (real Metadata.ProgramTable, sqlite3 still offered) fails closed.
			unbound, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(rel, rootID string) bool {
				return unboundReach.RecordRelation(rel, rootID, bothRoots)
			})
			if !ok || unbound.Reason != tc.wantReason || unbound.DirectQuery != "" {
				t.Fatalf("unbound resolution=%+v ok=%v want empty DirectQuery", unbound, ok)
			}

			// Unauthorized recipient omits the direct query.
			unauth, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(rel, rootID string) bool {
				return unauthorizedReach.RecordRelation(rel, rootID, bothRoots)
			})
			if !ok || unauth.Reason != tc.wantReason || unauth.DirectQuery != "" {
				t.Fatalf("unauthorized resolution=%+v ok=%v want empty DirectQuery", unauth, ok)
			}

			// Unrelated command, kind-only handle, file citation, or different kind omits the reason.
			for _, bad := range []string{"command#999999", "recall#1", "read#9", "scan#3"} {
				if unrelated, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{bad}, func(string, string) bool { return true }); ok {
					t.Fatalf("unrelated %q blamed %+v", bad, unrelated)
				}
			}

			// Executing the returned DirectQuery actually credits the record and clears
			// the uncredited attribution so subsequent unrelated failures don't blame it.
			_, recovered := runRecordsCommand(t, f, auth.DirectQuery)
			if len(recovered) != 1 || recovered[0].Kind != "recall" {
				t.Fatalf("executing DirectQuery %q delivered %+v, want 1 recall", auth.DirectQuery, recovered)
			}
			if after, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(string, string) bool { return true }); ok {
				t.Fatalf("successful recovery did not clear uncredited entry: %+v", after)
			}
		})
	}

	// Losing the specific root ("root-a") while retaining another ("root-b") removes
	// the recovery proposal for a root-bound entry.
	t.Run("losing specific root removes recovery while another root remains", func(t *testing.T) {
		evidence.ClearUncreditedRecords(f.Session)
		scanRel, ok := recordrelations.Lookup("scan_findings")
		if !ok {
			t.Fatal("scan_findings missing from catalog")
		}
		scanQuery := shell.DirectRecordQueryForDatabase(scanRel, scanRel.Database, "$db/records.db")
		if scanQuery == "" {
			t.Fatal("DirectRecordQueryForDatabase(scan_findings) returned empty query")
		}
		evidence.RecordUncreditedRecord(f.Session, evidence.UncreditedRecordEntry{
			Relation:     "scan_findings",
			EvidenceKind: "scan",
			Reason:       "aggregated",
			DirectQuery:  scanQuery,
			RootID:       "root-a",
			ProgramID:    "prog-root-a",
			Turn:         0,
		})
		evidence.BindUncreditedCommandHandle(f.Session, "prog-root-a", "command#7")
		kept, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#7"}, func(rel, rootID string) bool {
			return authorizedReach.RecordRelation(rel, rootID, bothRoots)
		})
		if !ok || kept.DirectQuery == "" {
			t.Fatalf("with root-a visible: %+v ok=%v want DirectQuery", kept, ok)
		}
		lost, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#7"}, func(rel, rootID string) bool {
			return authorizedReach.RecordRelation(rel, rootID, onlyRootB)
		})
		if !ok || lost.Reason != "aggregated" || lost.DirectQuery != "" {
			t.Fatalf("after losing root-a while keeping root-b: %+v ok=%v want empty DirectQuery", lost, ok)
		}
	})
}

func TestSettleRecordProvenancePerSourceMixedOutcomes(t *testing.T) {
	readers := &recordrelations.Readers{
		Messages: func(_ context.Context, req recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			all := []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "first line"},
				{MessageId: "M2", Ord: 2, Role: "assistant", CreatedAt: "2026-12-20T00:01:00Z", SourceSeq: 2, Body: "second line"},
			}
			if want, ok := req.Equal["message_id"].(string); ok {
				for _, row := range all {
					if row.MessageId == want {
						return []recordrelations.MessagesRow{row}, nil, nil
					}
				}
				return nil, nil, nil
			}
			return all, nil, nil
		},
	}
	f := wireRecordsSQLiteFixture(t, readers)

	t.Run("redirected pipeline stays cut while sibling non-projecting pipe omits unproven reason", func(t *testing.T) {
		evidence.ClearUncreditedRecords(f.Session)
		script := `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages WHERE message_id = 'm1'" > saved.txt; ` +
			`sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages WHERE message_id = 'M2'" | wc -l`
		out, del := runRecordsCommand(t, f, script)
		if len(del) != 0 {
			t.Fatalf("mixed uncredited command unexpectedly delivered %+v", del)
		}
		evidence.BindUncreditedCommandHandle(f.Session, out.ProgramID, "command#1")

		m1, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"record:messages/m1"}, func(string, string) bool { return true })
		if !ok || m1.Reason != "cut" {
			t.Fatalf("redirected m1 = %+v ok=%v, want cut", m1, ok)
		}
		if m2, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"record:messages/M2"}, func(string, string) bool { return true }); ok {
			t.Fatalf("unproven piped M2 must omit reason, got %+v", m2)
		}
	})

	t.Run("projected multi-stage redirected pipe records cut", func(t *testing.T) {
		evidence.ClearUncreditedRecords(f.Session)
		script := `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages WHERE message_id = 'm1'" | head -n 10 > piped.txt`
		_, del := runRecordsCommand(t, f, script)
		if len(del) != 0 {
			t.Fatalf("redirected pipe unexpectedly delivered %+v", del)
		}
		m1, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"record:messages/m1"}, func(string, string) bool { return true })
		if !ok || m1.Reason != "cut" {
			t.Fatalf("projected redirected m1 = %+v ok=%v, want cut", m1, ok)
		}
	})

	t.Run("redirected sqlite3 followed by unrelated echo stays cut", func(t *testing.T) {
		evidence.ClearUncreditedRecords(f.Session)
		script := `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages WHERE message_id = 'm1'" > only.txt; echo unrelated`
		_, del := runRecordsCommand(t, f, script)
		if len(del) != 0 {
			t.Fatalf("redirected command unexpectedly delivered %+v", del)
		}
		m1, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"record:messages/m1"}, func(string, string) bool { return true })
		if !ok || m1.Reason != "cut" {
			t.Fatalf("redirected m1 with sibling echo = %+v ok=%v, want cut", m1, ok)
		}
	})

	t.Run("non-matching grep filter omits unproven reason", func(t *testing.T) {
		evidence.ClearUncreditedRecords(f.Session)
		script := `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages WHERE message_id = 'm1'" | grep no_such_token || true`
		_, del := runRecordsCommand(t, f, script)
		if len(del) != 0 {
			t.Fatalf("filtered-empty command unexpectedly delivered %+v", del)
		}
		if m1, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"record:messages/m1"}, func(string, string) bool { return true }); ok {
			t.Fatalf("non-projecting grep m1 must omit unproven reason, got %+v", m1)
		}
	})

	t.Run("constant-emitting consumer omits unproven reason", func(t *testing.T) {
		evidence.ClearUncreditedRecords(f.Session)
		script := `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages WHERE message_id = 'm1'" | printf "constant\n"`
		_, del := runRecordsCommand(t, f, script)
		if len(del) != 0 {
			t.Fatalf("constant-emitting command unexpectedly delivered %+v", del)
		}
		if res, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"record:messages/m1"}, func(string, string) bool { return true }); ok {
			t.Fatalf("constant-emitting consumer must omit unproven reason, got %+v", res)
		}
	})

	t.Run("input-consuming stage emitting unrelated constant omits unproven reason across multiple records", func(t *testing.T) {
		evidence.ClearUncreditedRecords(f.Session)
		script := `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages" | awk 'END { print "constant" }'`
		_, del := runRecordsCommand(t, f, script)
		if len(del) != 0 {
			t.Fatalf("awk constant-emitting command unexpectedly delivered %+v", del)
		}
		for _, pin := range []string{"record:messages/m1", "record:messages/M2"} {
			if res, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{pin}, func(string, string) bool { return true }); ok {
				t.Fatalf("awk consuming input and printing constant must omit unproven reason for %s, got %+v", pin, res)
			}
		}
	})

	t.Run("mixed pass-through and transform stage omits unproven reason for transformed row", func(t *testing.T) {
		evidence.ClearUncreditedRecords(f.Session)
		script := `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages" | sed 's/second/SECOND/'`
		_, del := runRecordsCommand(t, f, script)
		if len(del) != 1 || del[0].SourceDelivery == nil || del[0].SourceDelivery.Source.SourceID != "record:messages/m1" {
			t.Fatalf("sed pass-through row deliveries = %+v, want only record:messages/m1", del)
		}
		if res, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"record:messages/M2"}, func(string, string) bool { return true }); ok {
			t.Fatalf("mixed pass-through/transform stage must not misclassify M2 as cut, got %+v", res)
		}
	})
}

func TestScalarVsAggregateMinMaxRecordCredit(t *testing.T) {
	readers := &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "first body"},
				{MessageId: "M2", Ord: 2, Role: "assistant", CreatedAt: "2026-12-20T00:01:00Z", SourceSeq: 2, Body: "second body"},
			}, nil, nil
		},
	}
	f := wireRecordsSQLiteFixture(t, readers)

	// Multi-argument scalar min/max (unquoted and quoted) alongside unmodified
	// identity and content columns preserve plain row provenance and earn credit.
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"scalar min", `SELECT message_id, body, min(ord, 10) FROM messages`},
		{"scalar max", `SELECT message_id, body, max(ord, 10) FROM messages`},
		{"quoted scalar min", `SELECT message_id, body, "min"(ord, 10) FROM messages`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, del := runRecordsCommand(t, f, `sqlite3 -readonly "$db/records.db" '`+tc.sql+`'`)
			if len(del) != 2 {
				t.Fatalf("%s delivered %d records, want 2: %+v", tc.name, len(del), del)
			}
		})
	}

	// Single-argument aggregate min/max (unquoted and quoted) and window OVER
	// withhold row credit and record aggregated provenance.
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"aggregate min", `SELECT message_id, body, min(ord) FROM messages`},
		{"aggregate max", `SELECT message_id, body, max(ord) FROM messages`},
		{"quoted aggregate min", `SELECT message_id, body, "min"(ord) FROM messages`},
		{"window over min", `SELECT message_id, body, min(ord) OVER () FROM messages`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence.ClearUncreditedRecords(f.Session)
			out, del := runRecordsCommand(t, f, `sqlite3 -readonly "$db/records.db" '`+tc.sql+`'`)
			if len(del) != 0 {
				t.Fatalf("%s unexpectedly delivered %+v", tc.name, del)
			}
			evidence.BindUncreditedCommandHandle(f.Session, out.ProgramID, "command#1")
			res, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(string, string) bool { return true })
			if !ok || res.Reason != "aggregated" {
				t.Fatalf("%s uncredited provenance = %+v ok=%v, want aggregated", tc.name, res, ok)
			}
		})
	}
}
