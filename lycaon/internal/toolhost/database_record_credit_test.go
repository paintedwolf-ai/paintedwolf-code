package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/closeoutevidence"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// wireRecordsSQLiteFixture serves readers from records.db and from the one
// root database, behind the real sqlite3 and its workspace frame.
func wireRecordsSQLiteFixture(t *testing.T, readers *recordrelations.Readers) *programtest.Fixture {
	t.Helper()
	f, _, _, _ := recordsFixture(t, []string{"root"})
	serveRecords(t, f, readers, func(string) *recordrelations.Readers { return readers })
	return f
}

func serveRecords(t *testing.T, f *programtest.Fixture, records *recordrelations.Readers, root func(rootID string) *recordrelations.Readers) {
	t.Helper()
	evidence.ClearUncreditedRecords(f.Session)
	t.Cleanup(func() { evidence.ClearUncreditedRecords(f.Session) })
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Host.RecordReaders = records
		tc.Host.RootRecordReaders = func(rootID, _ string) *recordrelations.Readers { return root(rootID) }
	}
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
			rootID := "r1"
			return []recordrelations.SourceChangesRow{
				{Epoch: "epoch-1", Seq: 7, RootId: &rootID, Path: "src/a.go", Actor: "coordinator", EffectKind: "write", Timestamp: "2026-12-20T00:00:00Z"},
			}, nil, nil
		},
		ScanFindings: func(context.Context, recordrelations.Request) ([]recordrelations.ScanFindingsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ScanFindingsRow{
				{ScanId: "scan-1", Fingerprint: "fp-1", Scanner: "gosec", Kind: "sast", RuleId: "G101", Severity: "high", State: "open", Summary: "hardcoded check"},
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

			// Authorized recipient receives structured reason + serving database.
			auth, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(rel, rootID string) bool {
				return authorizedReach.RecordRelation(rel, rootID, bothRoots)
			})
			if !ok || auth.Reason != tc.wantReason || auth.Relation != "messages" || auth.Database == "" {
				t.Fatalf("authorized resolution=%+v ok=%v want reason=%s with Database", auth, ok, tc.wantReason)
			}

			// Kind denial (sqlite3 still offered, SessionKind denied) omits serving database.
			kindDenied, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(rel, rootID string) bool {
				return kindDeniedReach.RecordRelation(rel, rootID, bothRoots)
			})
			if !ok || kindDenied.Reason != tc.wantReason || kindDenied.Database != "" {
				t.Fatalf("kind-denied resolution=%+v ok=%v want empty Database", kindDenied, ok)
			}

			// A profile without record access gets the reason but no direct query.
			withheld, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(rel, rootID string) bool {
				return withheldReach.RecordRelation(rel, rootID, bothRoots)
			})
			if !ok || withheld.Reason != tc.wantReason || withheld.Database != "" {
				t.Fatalf("withheld resolution=%+v ok=%v want empty Database", withheld, ok)
			}

			// Unauthorized recipient omits the serving database.
			unauth, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(rel, rootID string) bool {
				return unauthorizedReach.RecordRelation(rel, rootID, bothRoots)
			})
			if !ok || unauth.Reason != tc.wantReason || unauth.Database != "" {
				t.Fatalf("unauthorized resolution=%+v ok=%v want empty Database", unauth, ok)
			}

			// Unrelated command, kind-only handle, file citation, or different kind omits the reason.
			for _, bad := range []string{"command#999999", "recall#1", "read#9", "scan#3"} {
				if unrelated, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{bad}, func(string, string) bool { return true }); ok {
					t.Fatalf("unrelated %q blamed %+v", bad, unrelated)
				}
			}

			// Executing the direct query against the returned serving database actually credits
			// the record and clears the uncredited attribution.
			msgRel, _ := recordrelations.Lookup("messages")
			direct := directRecordQuery(msgRel, msgRel.Database, auth.Database)
			_, recovered := runRecordsCommand(t, f, direct)
			if len(recovered) != 1 || recovered[0].Kind != "recall" {
				t.Fatalf("executing DirectQuery %q delivered %+v, want 1 recall", direct, recovered)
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
		scanQuery := directRecordQuery(scanRel, scanRel.Database, `"$db/root.db"`)
		if scanQuery == "" {
			t.Fatal("DirectRecordQuery(scan_findings) returned empty query")
		}
		evidence.RecordUncreditedRecord(f.Session, evidence.UncreditedRecordEntry{
			Relation:     "scan_findings",
			EvidenceKind: "scan",
			Reason:       "aggregated",
			Database:     `"$db/root.db"`,
			Query:        scanQuery,
			RootID:       "root-a",
			ProgramID:    "prog-root-a",
			Turn:         0,
		})
		evidence.BindUncreditedCommandHandle(f.Session, "prog-root-a", "command#7")
		kept, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#7"}, func(rel, rootID string) bool {
			return authorizedReach.RecordRelation(rel, rootID, bothRoots)
		})
		if !ok || kept.Database == "" {
			t.Fatalf("with root-a visible: %+v ok=%v want Database", kept, ok)
		}
		lost, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#7"}, func(rel, rootID string) bool {
			return authorizedReach.RecordRelation(rel, rootID, onlyRootB)
		})
		if !ok || lost.Reason != "aggregated" || lost.Database != "" {
			t.Fatalf("after losing root-a while keeping root-b: %+v ok=%v want empty Database", lost, ok)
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

func oneRow[R any](row R) func(context.Context, recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
	return func(context.Context, recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
		return []R{row}, nil, nil
	}
}

func evidenceReaders(session, rootID string) *recordrelations.Readers {
	body, high, openStr, openState, opengrep := "words", api.FindingLevelHigh, "open", api.CodeScanStatusComplete, "opengrep"
	exit := int64(1)
	return &recordrelations.Readers{
		MessageParts:      oneRow(recordrelations.MessagePartsRow{MessageId: "m1", PartOrd: 1, Kind: "text", Body: &body}),
		Messages:          oneRow(recordrelations.MessagesRow{MessageId: "m1", Ord: 1, Role: "user", CreatedAt: "2026-12-20T00:00:00Z", Body: body}),
		Observations:      oneRow(recordrelations.ObservationsRow{HandleId: "h1", SessionId: session, Tool: "command", Kind: "command", Status: "completed", CreatedAt: "2026-12-20T00:00:00Z"}),
		ObservationLines:  oneRow(recordrelations.ObservationLinesRow{HandleId: "h1", SessionId: session, LineNo: 1, Text: "line"}),
		Output:            oneRow(recordrelations.OutputRow{Seq: 1, Epoch: "run-1", TaskId: "t1", EndOffset: 4, Text: "line"}),
		ProcessDetails:    oneRow(recordrelations.ProcessDetailsRow{Id: "t1", Incarnation: "run-1", Mode: "background", Command: "make", ExitCode: &exit, StartedAt: "2026-12-20T00:00:00Z"}),
		Secrets:           oneRow(recordrelations.SecretsRow{Reference: "s1", Name: "token", Scope: "chat", Origin: "settings_entered", State: "active", CreatedAt: "2026-12-20T00:00:00Z"}),
		ScanComparison:    oneRow(recordrelations.ScanComparisonRow{RootId: rootID, ChangeKind: "new", Fingerprint: "f1", Severity: high, RuleId: "R1", BaselineScanId: "scan-0"}),
		ScanFindings:      oneRow(recordrelations.ScanFindingsRow{ScanId: "scan-1", Fingerprint: "f1", Scanner: opengrep, Kind: api.FindingKindSAST, RuleId: "R1", Severity: high, State: openStr, RootId: &rootID, Summary: "summary"}),
		ScanTotals:        oneRow(recordrelations.ScanTotalsRow{RootId: rootID, Severity: &high, State: &openState, Scanner: &opengrep, FindingCount: 1}),
		ScanTotalsForPass: oneRow(recordrelations.ScanTotalsForPassRow{RootId: rootID, ScanId: "scan-1", Severity: &high, State: &openState, Scanner: &opengrep, FindingCount: 1}),
		SourceChanges:     oneRow(recordrelations.SourceChangesRow{Epoch: "e-" + rootID, Seq: 1, RootId: &rootID, Path: "a.go", Actor: "coordinator", EffectKind: api.SourceChangeOpWrite, ChangeClass: "edit", Timestamp: "2026-12-20T00:00:00Z"}),
		SourceDiff: func(_ context.Context, req recordrelations.Request) ([]recordrelations.SourceDiffRow, []recordrelations.Incomplete, error) {
			req.ShowsFileText(recordrelations.FileText{RootID: rootID, Path: "a.go", Text: "line"})
			return []recordrelations.SourceDiffRow{{Hunk: 1, Op: "+", Text: "line"}}, nil, nil
		},
		FileTextShown:     func(context.Context, recordrelations.FileText) error { return nil },
		SourceLines:       oneRow(recordrelations.SourceLinesRow{RootId: rootID, Path: "a.go", StartLine: 1, EndLine: 2, Actor: "coordinator"}),
	}
}

// Whatever database serves an evidence relation, and whether its rows earn
// credit or not, the query offered for it opens that database and earns the
// credit. A relation with arguments has no query that stands alone.
func TestOfferedRecordQueriesOpenTheDatabaseThatServed(t *testing.T) {
	arguments := map[recordrelations.Name]string{
		recordrelations.ScanComparison:    `('scan-1', 'scan-0')`,
		recordrelations.ScanTotals:        `('scan-1')`,
		recordrelations.ScanTotalsForPass: `('pass-1')`,
		recordrelations.SourceDiff:        `('a.go', 'v1', 'v2')`,
		recordrelations.ObservationLines:  ` WHERE handle_id = 'h1'`,
	}
	f, _, _, _ := recordsFixture(t, []string{"one", "two"}, "secret_generate")
	serveRecords(t, f, evidenceReaders(f.Session, ""), func(rootID string) *recordrelations.Readers { return evidenceReaders(f.Session, rootID) })

	resolve := func(t *testing.T, handle string) (query, root string) {
		t.Helper()
		got, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{handle}, func(_, rootID string) bool { root = rootID; return true })
		if !ok {
			t.Fatalf("no uncredited read under %s", handle)
		}
		if got.Database == "" {
			return "", root
		}
		if got.Query != "" {
			return "sqlite3 -readonly " + got.Database + ` "` + got.Query + `"`, root
		}
		rel, _ := recordrelations.Lookup(got.Relation)
		return directRecordQuery(rel, rel.Database, got.Database), root
	}
	for _, rel := range recordrelations.All() {
		if rel.Evidence.Kind == "" || rel.Evidence.Kind == "none" {
			continue
		}
		served, wantRoot := `"$db/`+workspace.RecordsName+`"`, ""
		if rel.Database == recordrelations.RootDatabase {
			served, wantRoot = `"$db/two.db"`, "r2"
		}
		columns := slices.Clone(rel.Evidence.Identity)
		for _, column := range rel.Evidence.Content {
			if !slices.Contains(columns, column) {
				columns = append(columns, column)
			}
		}
		attached := strings.Trim(served, `"`)
		for route, open := range map[string]struct{ command, table string }{
			"opened directly":        {`sqlite3 -readonly ` + served + ` "`, string(rel.Name)},
			"attached to a root":     {`sqlite3 -readonly "$db/one.db" "ATTACH '` + attached + `' AS served; `, "served." + string(rel.Name)},
			"attached to records.db": {`sqlite3 -readonly "$db/records.db" "ATTACH '` + attached + `' AS served; `, "served." + string(rel.Name)},
		} {
			if rel.Database == recordrelations.RecordsDatabase && route == "attached to records.db" {
				continue
			}
			t.Run(string(rel.Name)+" "+route, func(t *testing.T) {
				from := " FROM " + open.table + arguments[rel.Name]
				rows := open.command + "SELECT " + strings.Join(columns, ", ") + from + `"`
				_, delivered := runRecordsCommand(t, f, rows)
				if len(delivered) != 1 || delivered[0].Kind != string(rel.Evidence.Kind) || delivered[0].SourceDelivery == nil {
					t.Fatalf("%s delivered %+v, want one %s record", rows, delivered, rel.Evidence.Kind)
				}
				pin := delivered[0].SourceDelivery.Source.SourceID

				check := func(what, query, root string) {
					t.Helper()
					if len(rel.Arguments) > 0 {
						if query != "" {
							t.Errorf("%s offers %q for a relation with arguments", what, query)
						}
						return
					}
					if root != wantRoot {
						t.Errorf("%s belongs to root %q, want %q", what, root, wantRoot)
					}
					if !strings.HasPrefix(query, "sqlite3 -readonly "+served+" ") {
						t.Fatalf("%s offers %q, want one that opens %s", what, query, served)
					}
					if _, again := runRecordsCommand(t, f, query); len(again) != 1 || again[0].SourceDelivery == nil || again[0].SourceDelivery.Source.SourceID != pin {
						t.Errorf("%s offers %q, which delivers %+v, want %s", what, query, again, pin)
					}
				}
				evidence.ClearUncreditedRecords(f.Session)
				runRecordsCommand(t, f, rows+" > kept.txt")
				query, root := resolve(t, pin)
				check("a record that was cut", query, root)

				evidence.ClearUncreditedRecords(f.Session)
				out, _ := runRecordsCommand(t, f, open.command+"SELECT count(*)"+from+`"`)
				evidence.BindUncreditedCommandHandle(f.Session, out.ProgramID, "command#1")
				query, root = resolve(t, "command#1")
				check("an aggregated read", query, root)
			})
		}
	}
}

// Each reason a record answer can be incomplete has an explanation of its own.
func TestEveryIncompleteReasonIsExplained(t *testing.T) {
	recordsFixture(t, nil)
	explained := map[string]recordrelations.IncompleteReason{}
	for _, reason := range recordrelations.IncompleteReasons() {
		meaning, err := incompleteMeaning(t.Context(), shell.Result{IncompleteEvidence: true, Coverage: []recordrelations.CoverageEntry{{Relation: recordrelations.ScanFindings, Reason: reason}}})
		testutil.FailErr(t, "incomplete meaning", err)
		_, explanation, _ := strings.Cut(meaning, "("+string(reason)+"):")
		if explanation = strings.Trim(explanation, " ."); explanation == "" || explained[explanation] != "" {
			t.Errorf("%s: explanation %q, also that of %q", reason, explanation, explained[explanation])
		}
		explained[explanation] = reason
	}
}

// Exercise the policy's actual command against the records it is meant to recover.
func TestCitationRecoveryReadsTheCitedRow(t *testing.T) {
	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "load rules", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load policy", err)
	f := wireRecordsSQLiteFixture(t, evidenceReaders("session", ""))
	reach := promptstest.RecordsReach(t, recordrelations.Reach{}, "command")
	ctx := toolreach.WithRequest(t.Context(), reach)
	for _, code := range []policycode.Code{
		policycode.SynthCitationUnverifiable, policycode.SubmitVerdictCitationUngrounded,
		policycode.SynthHandleNotInLegs, policycode.InvestCitationUnverifiable,
		policycode.InvestHandleNotObserved, policycode.MidTurnNoteHandleUnground, policycode.WorkerEvidenceHandleUnknown,
	} {
		t.Run(code.String(), func(t *testing.T) {
			rule, ok := rules.Get(code.String())
			if !ok {
				t.Fatalf("no recovery rule for %s", code)
			}
			gc := oar.NewGuardContext()
			tools.RegisterRecoveryFacts(ctx, gc)
			gc.ObservationData = evidence.ResolvedUncreditedCitation{
				Reason: "cut", Relation: "messages", Database: `"$db/records.db"`,
				Query: "SELECT message_id, body FROM messages WHERE message_id = 'm1'",
			}.Facts()
			steps := oar.ResolveNextSteps(ctx, rule, gc)
			testutil.FailErr(t, "resolve citation recovery", steps.Err)
			if len(steps.Calls) != 1 {
				t.Fatalf("recovery calls = %v", steps.Calls)
			}
			script, _ := steps.Calls[0].Args["command"].(string)
			out, delivered := runRecordsCommand(t, f, script)
			if out.Status != 0 || len(delivered) != 1 || delivered[0].SourceDelivery == nil ||
				delivered[0].SourceDelivery.Source.SourceID != "record:messages/m1" {
				t.Fatalf("recovery %q returned status %d and records %+v", script, out.Status, delivered)
			}
		})
	}
}

// DirectRecordQuery returns an executable read-only sqlite3 query for rel's
// identity and content columns, or "" if a database of the given kind does not
// serve rel or rel needs function arguments. operand is the quoted command word
// for that database.
func directRecordQuery(rel recordrelations.Relation, kind recordrelations.Database, operand string) string {
	if rel.Name == "" || operand == "" || rel.Database != kind || len(rel.Arguments) > 0 || len(rel.Evidence.Identity) == 0 || len(rel.Evidence.Content) == 0 {
		return ""
	}
	cols := make([]string, 0, len(rel.Evidence.Identity)+len(rel.Evidence.Content))
	seen := map[string]bool{}
	for _, c := range append(append([]string(nil), rel.Evidence.Identity...), rel.Evidence.Content...) {
		if !seen[c] {
			seen[c] = true
			cols = append(cols, c)
		}
	}
	q := "SELECT " + strings.Join(cols, ", ") + " FROM " + string(rel.Name)
	if len(rel.Requires) > 0 {
		preds := make([]string, 0, len(rel.Requires))
		for _, req := range rel.Requires {
			if req.Column == "" || req.From.Relation == "" || req.From.Column == "" {
				return ""
			}
			sub := "SELECT " + req.From.Column + " FROM " + string(req.From.Relation)
			if req.From.Order != "" {
				sub += " ORDER BY " + req.From.Order + " DESC"
			}
			sub += " LIMIT 1"
			preds = append(preds, req.Column+" = ("+sub+")")
		}
		q += " WHERE " + strings.Join(preds, " AND ")
	}
	return "sqlite3 -readonly " + operand + ` "` + q + `"`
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
