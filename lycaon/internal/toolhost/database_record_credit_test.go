package toolhost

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
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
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

// emptyGraph is a root with no source, so a root query reads only its records.
type emptyGraph struct{}

func (emptyGraph) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{ID: "empty", ContentDigest: "empty", Tables: map[string][][]any{
		"snapshot": {{int64(relation.SchemaVersion), "empty", "root", nil, int64(0)}},
	}}, nil
}

type pipelineRecordsBroker struct {
	readers *recordrelations.Readers
}

func (b pipelineRecordsBroker) Open(_ context.Context, operand string, _ bool) (*shell.Lease, error) {
	ok := func(context.Context) error { return nil }
	if filepath.Base(operand) != "records.db" {
		return &shell.Lease{
			RootID:        "root-1",
			New:           true,
			Memory:        true,
			ReadOnly:      true,
			Source:        emptyGraph{},
			RecordReaders: b.readers,
			Validate:      ok,
			Close:         func() error { return nil },
		}, nil
	}
	return &shell.Lease{
		RootID:        "records",
		New:           true,
		Memory:        true,
		ReadOnly:      true,
		Records:       true,
		RecordReaders: b.readers,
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
						databases := recordDatabases{records: `"$db/records.db"`}
						out := &databaseOutput{
							sink: streams.Output,
							onRecordPin: func(pin toolcontract.SourcePin) {
								recordEmittedPin(tc.Effects.Out, pin, sink, pipe, databases, "")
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
						recordDatabaseUncreditedReads(tc.Effects.Out, res.UncreditedRecordReads, databases, "")
						if err != nil {
							if witness := out.closure(err); witness != nil {
								return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, witness
							}
							return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err
						}
						return toolcontract.ProducerResult{Status: res.Status, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
					},
				}, nil
			},
		}
		return owners, nil
	}
	return f
}

// The other tests here replace the sqlite3 operation to feed it fixture rows. This one
// keeps the real operation, so the credit it records itself is what is checked.
func TestRealSQLiteCommandRecordsItsOwnCredit(t *testing.T) {
	f, _, _, _ := recordsFixture(t, nil)
	evidence.ClearUncreditedRecords(f.Session)
	t.Cleanup(func() { evidence.ClearUncreditedRecords(f.Session) })
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Host.RecordReaders = &recordrelations.Readers{
			Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
				return []recordrelations.MessagesRow{
					{MessageId: "m1", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "first line"},
				}, nil, nil
			},
		}
	}

	_, delivered := runRecordsCommand(t, f, `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages"`)
	if len(delivered) != 1 || delivered[0].SourceDelivery == nil || delivered[0].SourceDelivery.Source.SourceID != "record:messages/m1" {
		t.Fatalf("delivered records = %+v, want record:messages/m1", delivered)
	}

	out, delivered := runRecordsCommand(t, f, `sqlite3 -readonly "$db/records.db" "SELECT count(*) FROM messages"`)
	if len(delivered) != 0 {
		t.Fatalf("a count delivered %+v", delivered)
	}
	evidence.BindUncreditedCommandHandle(f.Session, out.ProgramID, "command#1")
	got, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(string, string) bool { return true })
	if !ok || got.Reason != "aggregated" || got.Relation != "messages" {
		t.Fatalf("uncredited read = %+v ok=%v, want an aggregated read of messages", got, ok)
	}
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
				{Epoch: "epoch-1", Seq: 7, RootId: &rootID, Path: "src/a.go", Actor: "coordinator", EffectKind: "edit", Timestamp: "2026-12-20T00:00:00Z"},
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
		{"source_changes", `sqlite3 -readonly "$db/root.db" "SELECT epoch, seq, path FROM source_changes"`, "provenance", "record:source_changes/epoch-1/7", "epoch-1|7|src/a.go"},
		{"scan_findings", `sqlite3 -readonly "$db/root.db" "SELECT scan_id, fingerprint, rule_id, summary FROM scan_findings"`, "scan", "record:scan_findings/scan-1/fp-1", "G101"},
	}
	for _, tc := range cases {
		out, del := runRecordsCommand(t, f, tc.sql)
		if !strings.Contains(out.Stdout, tc.wantBody) {
			t.Fatalf("%s: stdout %q missing expected body %q", tc.name, out.Stdout, tc.wantBody)
		}
		if len(del) != 1 || del[0].Kind != tc.wantKind || del[0].SourceDelivery == nil || del[0].SourceDelivery.Source.SourceID != tc.wantSource {
			t.Fatalf("%s: deliveries=%+v want 1 %s/%s", tc.name, del, tc.wantKind, tc.wantSource)
		}
		if tc.name == "messages_multiline" {
			sd := del[0].SourceDelivery
			reloaded, err := sessions.Evidence.LoadLedger(ctx, f.Session)
			testutil.FailErr(t, "reload ledger for multiline record", err)
			var matched *evidence.Record
			for _, rec := range reloaded.Handles {
				if rec.SourceDelivery != nil && rec.SourceDelivery.Source.SourceID == sd.Source.SourceID && rec.SourceDelivery.DeliveryID == sd.DeliveryID {
					copyRec := rec
					matched = &copyRec
					break
				}
			}
			if matched == nil {
				t.Fatalf("reloaded ledger missing delivery %s/%s", sd.Source.SourceID, sd.DeliveryID)
			}
			if len(matched.Body) < 2 {
				t.Fatalf("reloaded multiline record body = %q, want >= 2 lines", matched.Body)
			}
			joined := strings.Join(matched.Body, "\n")
			if !strings.Contains(joined, "first line") || !strings.Contains(joined, "second line") {
				t.Fatalf("reloaded multiline record body = %q, want both lines", joined)
			}
			if got := matched.SourceDelivery; got.StartLine != 1 || got.EndLine != len(matched.Body) {
				t.Fatalf("reloaded multiline record spans lines %d to %d, want 1 to %d", got.StartLine, got.EndLine, len(matched.Body))
			}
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
		{ID: "no_records_profile", Tools: map[string]bool{"command": true}, CommandEffects: readOnly, Records: []recordrelations.Kind{}},
	})
	recExec := toolexecution.NewExecutor(
		toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(recBoundary), nil),
		tools.NewDefaultRegistry(),
		"records_profile",
	)
	recordsTable, err := recExec.Metadata.ProgramTable(t.Context(), platform.ToolFilter{ProfileID: "records_profile"})
	testutil.FailErr(t, "ProgramTable records_profile", err)
	withheldTable, err := recExec.Metadata.ProgramTable(t.Context(), platform.ToolFilter{ProfileID: "no_records_profile"})
	testutil.FailErr(t, "ProgramTable no_records_profile", err)

	authorizedReach := toolreach.Offered([]string{"command"}).WithProgramTable(recordsTable)
	// Actual kind denial (RecordsReach denies SessionKind while sqlite3 remains offered).
	kindDeniedReach := toolreach.Offered([]string{"command"}).WithProgramTable(
		recordsTable.WithRecordRelations(func(rel, _ string) bool {
			meta, ok := recordrelations.Lookup(rel)
			return ok && meta.Kind != recordrelations.SessionKind
		}),
	)
	// The profile withholds every record kind while still offering sqlite3.
	withheldReach := toolreach.Offered([]string{"command"}).WithProgramTable(withheldTable)
	if !withheldReach.ProgramMode("sqlite3", "query") {
		t.Fatal("no_records_profile must still offer sqlite3 queries")
	}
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

			// A profile without record access gets the reason but no direct query.
			withheld, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(rel, rootID string) bool {
				return withheldReach.RecordRelation(rel, rootID, bothRoots)
			})
			if !ok || withheld.Reason != tc.wantReason || withheld.DirectQuery != "" {
				t.Fatalf("withheld resolution=%+v ok=%v want empty DirectQuery", withheld, ok)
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
		scanQuery := shell.DirectRecordQuery(scanRel, scanRel.Database, `"$db/records.db"`)
		if scanQuery == "" {
			t.Fatal("DirectRecordQuery(scan_findings) returned empty query")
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

func multilineRecordFixture(t *testing.T) *programtest.Fixture {
	t.Helper()
	return wireRecordsSQLiteFixture(t, &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "first line\nsecond line"},
			}, nil, nil
		},
	})
}

const multilineRecordQuery = `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages"`
const multilineRecordOutput = "m1|first line\nsecond line\n"

func TestRepeatedRecordRedirectPreservesCutAcrossPipeOrder(t *testing.T) {
	const pipe = multilineRecordQuery + " | wc -l"
	const redirect = multilineRecordQuery + " > saved.txt"
	for _, tc := range []struct {
		name, script string
		credited     bool
	}{
		{"pipe first", pipe + "; " + redirect, false},
		{"redirect first", redirect + "; " + pipe, false},
		{"also shown", pipe + "; " + redirect + "; " + multilineRecordQuery, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := multilineRecordFixture(t)
			out, delivered := runRecordsCommand(t, f, tc.script)
			saved, err := os.ReadFile(filepath.Join(f.Dir, "saved.txt"))
			testutil.FailErr(t, "read redirected record", err)
			if string(saved) != multilineRecordOutput || strings.TrimSpace(strings.TrimSuffix(out.Stdout, multilineRecordOutput)) != "2" {
				t.Fatalf("redirected bytes %q, pipeline stdout %q", saved, out.Stdout)
			}
			reason, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"record:messages/m1"}, func(string, string) bool { return true })
			if tc.credited {
				if ok || len(delivered) != 1 || delivered[0].SourceDelivery == nil || delivered[0].SourceDelivery.Source.SourceID != "record:messages/m1" || !strings.HasSuffix(out.Stdout, multilineRecordOutput) {
					t.Fatalf("stdout %q deliveries %+v, uncredited %+v (%v)", out.Stdout, delivered, reason, ok)
				}
			} else if len(delivered) != 0 || !ok || reason.Reason != "cut" {
				t.Fatalf("deliveries %+v, uncredited %+v (%v), want cut", delivered, reason, ok)
			}
		})
	}
}

func TestDeliveredRecordReceiptFailureDoesNotReportCut(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failReceipt bool
		wantLinks   int
	}{
		{"linked", false, 1},
		{"owner committed before receipt fault", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := multilineRecordFixture(t)
			sessions := store.NewSQL(f.Database)
			sessions.SetDataDir(t.TempDir())
			f.Runtime.SourceObserver = sessions.Evidence
			if tc.failReceipt {
				_, err := f.Database.ExecContext(t.Context(), `CREATE TRIGGER reject_delivery BEFORE INSERT ON invocation_program_deliveries
					BEGIN SELECT RAISE(ABORT, 'delivery receipt fault'); END`)
				testutil.FailErr(t, "install receipt fault", err)
			}
			out, _ := runRecordsCommand(t, f, multilineRecordQuery)
			ledger, err := sessions.Evidence.LoadLedger(t.Context(), f.Session)
			testutil.FailErr(t, "reload owner evidence", err)
			fact := ledger.Handles["recall#1"].SourceDelivery
			if out.Stdout != multilineRecordOutput || fact == nil || fact.Source.SourceID != "record:messages/m1" {
				t.Fatalf("stdout %q, durable evidence %+v", out.Stdout, ledger.Handles)
			}
			var links int
			err = f.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM invocation_program_deliveries WHERE source_owner_ref = ?`, "recall#1").Scan(&links)
			testutil.FailErr(t, "read delivery receipts", err)
			if links != tc.wantLinks {
				t.Fatalf("owner receipt count %d, want %d", links, tc.wantLinks)
			}
			if reason, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"record:messages/m1"}, func(string, string) bool { return true }); ok {
				t.Fatalf("fully delivered record marked uncredited %+v", reason)
			}
		})
	}
}
