package toolhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/closeoutevidence"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// The command receipt proves the displayed row, not the source it describes.
// Load the committed ledger so this covers the actual citation boundary.
func checkQueryCitations(t *testing.T, f *programtest.Fixture) {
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
}

func makeRecordPin(relation, identity string, rowBytes []byte) toolcontract.SourcePin {
	sum := sha256.Sum256(rowBytes)
	digest := hex.EncodeToString(sum[:])
	return toolcontract.SourcePin{
		SourceID:       "record:" + relation + "/" + identity,
		Revision:       digest,
		SHA256:         digest,
		Representation: toolcontract.UTF8SourceBytes,
		StartByte:      0,
		EndByte:        int64(len(rowBytes)),
	}
}

func TestRecordDeliveryCreditAndCitationGrounding(t *testing.T) {
	f := programtest.New(t, programtest.Options{})
	ctx := t.Context()
	sessions := store.NewSQL(f.Database)
	sessions.SetDataDir(t.TempDir())

	cases := []struct {
		relation   string
		identity   string
		kind       string
		row        string
		wantPrefix string
	}{
		{"messages", "m1", "recall", "m1|observed recall body\n", "recall#"},
		{"source_lines", "root-1/src%2Fa.go/1", "provenance", "root-1|src/a.go|1|coordinator\n", "provenance#"},
		{"scan_findings", "scan-1/fp-1", "scan", "scan-1|fp-1|G101|hardcoded check\n", "scan#"},
	}

	var handles []string
	for i, tc := range cases {
		raw := []byte(tc.row)
		pin := makeRecordPin(tc.relation, tc.identity, raw)
		mapping := toolcontract.StreamSourceMapping{
			Source:          pin,
			SourceStartByte: 0,
			SourceEndByte:   int64(len(raw)),
			OutputStartByte: 0,
			OutputEndByte:   int64(len(raw)),
		}
		obs, err := evidence.ConfirmDeliveredRecord(tc.relation, tc.identity, tc.kind, pin, raw, mapping, "resp-1", fmt.Sprintf("del-%d", i))
		testutil.FailErr(t, "confirm delivered record", err)

		handle, err := sessions.Evidence.CommitDeliveredSource(ctx, f.Session, obs)
		testutil.FailErr(t, "commit delivered record", err)
		if !strings.HasPrefix(handle, tc.wantPrefix) {
			t.Fatalf("relation=%s handle=%q want prefix %q", tc.relation, handle, tc.wantPrefix)
		}
		handles = append(handles, handle)

		// Cut mid-content earns nothing.
		cut := raw[:len(raw)-5]
		cutMapping := mapping
		cutMapping.SourceEndByte = int64(len(cut))
		cutMapping.OutputEndByte = int64(len(cut))
		if _, err := evidence.ConfirmDeliveredRecord(tc.relation, tc.identity, tc.kind, pin, cut, cutMapping, "resp-1", fmt.Sprintf("cut-%d", i)); err == nil {
			t.Fatalf("relation=%s: cut row unexpectedly confirmed", tc.relation)
		}

		// Screened/modified cell earns nothing.
		screened := append([]byte(nil), raw...)
		screened[len(screened)-2] = 'X'
		if _, err := evidence.ConfirmDeliveredRecord(tc.relation, tc.identity, tc.kind, pin, screened, mapping, "resp-1", fmt.Sprintf("screened-%d", i)); err == nil {
			t.Fatalf("relation=%s: screened row unexpectedly confirmed", tc.relation)
		}
	}

	ledger, err := sessions.Evidence.LoadLedger(ctx, f.Session)
	testutil.FailErr(t, "load ledger", err)
	roots := evidence.CitationRoots{ProjectDir: f.Dir}

	for i, tc := range cases {
		h := handles[i]
		bare := evidence.ResolveObservation(roots, ledger, h, evidence.Triple{})
		if bare.Verdict != evidence.VerdictTraced {
			t.Fatalf("handle %s bare verdict=%+v want traced", h, bare)
		}
		excerpt := strings.TrimSuffix(tc.row, "\n")
		matched := evidence.ResolveObservation(roots, ledger, h, evidence.Triple{Excerpt: excerpt})
		if matched.Verdict != evidence.VerdictMatched {
			t.Fatalf("handle %s excerpt verdict=%+v want matched", h, matched)
		}
		wrong := evidence.ResolveObservation(roots, ledger, h, evidence.Triple{Excerpt: "unobserved claim text"})
		if wrong.Verdict != evidence.VerdictUnverifiable {
			t.Fatalf("handle %s wrong excerpt verdict=%+v want unverifiable", h, wrong)
		}
	}

	// Grounding gate accepts all three credited record handles cleanly.
	sess, err := sessions.Sessions.Get(ctx, f.Session)
	testutil.FailErr(t, "load session", err)
	route := surface.ResolveTurnProfile(api.CoordinatorRunContext{}, sess, nil)
	reader := closeoutevidence.New(sessions.Sessions, sessions.Evidence)
	for _, h := range handles {
		draft := guidance.ParseCloseoutDraft("Verified ["+h+"]", guidance.DraftParseOptions(roots, ledger))
		verdict, err := guard.EvaluateCoordinatorCloseoutGrounding(ctx, reader, sess, nil, route.SurfaceID, draft, roots)
		testutil.FailErr(t, "evaluate closeout", err)
		if verdict.Code != "" || verdict.Grounding == nil || !verdict.Grounding.Traced || len(verdict.Resolved.Issues) != 0 {
			t.Fatalf("handle %s failed closeout grounding: %+v", h, verdict)
		}
	}
}

func TestSevenCitationRejectionsRenderUncreditedReason(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint config", err)
	formatter := guidance.NewStaticRejectFormatter(cfg)

	codes := []string{
		guidance.InvestCitationUnverifiableCode,
		guidance.InvestHandleNotObservedCode,
		guidance.SynthCitationUnverifiableCode,
		guidance.SynthHandleNotInLegsCode,
		guidance.WorkerEvidenceHandleUnknownCode,
		guidance.MidTurnNoteHandleUngroundCode,
		guidance.VerdictCitationUngroundedCode,
	}
	reasons := []struct {
		value string
		want  string
	}{
		{"transformed", "(transformed)"},
		{"aggregated", "(aggregated)"},
		{"cut", "(cut)"},
		{"not_identified", "(not_identified)"},
	}

	// Verify all 7 policies declare the 4 scenarios in the stock pack.
	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "oar loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load oar rules", err)

	for _, code := range codes {
		rule, ok := rules.Get(code)
		if !ok {
			t.Fatalf("missing policy rule %s", code)
		}
		scenarioIDs := map[string]bool{}
		for _, sc := range rule.Scenarios {
			scenarioIDs[sc.ID] = true
		}
		for _, r := range reasons {
			wantScenario := "uncredited_" + r.value
			if !scenarioIDs[wantScenario] {
				t.Errorf("policy %s missing scenario %s", code, wantScenario)
			}
			body, err := formatter.Format(code, map[string]any{
				"offender_count":             1,
				"offenders_omitted":          0,
				"offenders_sample":           "recall#1",
				"review_ungrounded_sample":   []string{"recall#1"},
				"citation_uncredited_reason": r.value,
			})
			if err != nil || !strings.Contains(body, r.want) {
				t.Errorf("policy %s reason=%s rendered without %q: err=%v body=%s", code, r.value, r.want, err, body)
			}
		}
		emptyBody, err := formatter.Format(code, map[string]any{
			"offender_count":           1,
			"offenders_omitted":        0,
			"offenders_sample":         "recall#1",
			"review_ungrounded_sample": []string{"recall#1"},
		})
		if err != nil || strings.Contains(emptyBody, "without earning evidence credit") {
			t.Errorf("policy %s leaked uncredited reason when empty: err=%v body=%s", code, err, emptyBody)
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

func TestRecordCreditPipelinesMatchFileReadParity(t *testing.T) {
	f, _, _, _ := recordsFixture(t, nil)
	ctx := t.Context()

	const row1 = "m1|first recall line\n"
	const row2 = "M2|second recall line\n"
	testutil.FailErr(t, "write parity file", os.WriteFile(filepath.Join(f.Dir, "rows.txt"), []byte(row1+row2), 0o600))

	readers := &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "first recall line"},
				{MessageId: "M2", Ord: 2, Role: "assistant", CreatedAt: "2026-12-20T00:01:00Z", SourceSeq: 2, Body: "second recall line"},
			}, nil
		},
	}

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
						out := &databaseOutput{sink: streams.Output}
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
							tc.Effects.Out.AddUncreditedRecordRead(tools.UncreditedRecordRead{Relation: u.Relation, Reason: u.Reason})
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

	run := func(t *testing.T, script string) (command.ProgramOutcome, []evidence.Record) {
		t.Helper()
		before := len(f.Delivered())
		raw, err := f.Call(t, ctx, script)
		testutil.FailErr(t, "call "+script, err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &out))
		if out.Status != 0 {
			t.Fatalf("%s: status=%d stderr=%q", script, out.Status, out.Stderr)
		}
		all := f.Delivered()
		return out, all[before:]
	}

	const baseSQL = `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages"`

	// Direct read: credits both rows with recall kind.
	_, direct := run(t, baseSQL)
	if len(direct) != 2 || direct[0].Kind != "recall" || direct[1].Kind != "recall" {
		t.Fatalf("direct read deliveries=%+v want 2 recall records", direct)
	}

	// Parity across pipeline stages: stages that keep file credit keep record credit,
	// and stages that drop file credit drop record credit.
	for _, stage := range []struct {
		name      string
		pipe      string
		wantRecs  int
		wantFiles int
	}{
		{"head keeps surviving row", ` | head -n 1`, 1, 1},
		{"grep keeps matching row", ` | grep second`, 1, 1},
		{"sed duplicate credits once per row", ` | sed 'p'`, 2, 2},
		{"wc -l drops credit", ` | wc -l`, 0, 0},
		{"sort uniq -c drops credit", ` | sort | uniq -c`, 0, 0},
		{"redirect drops credit", ` > redirected.txt`, 0, 0},
	} {
		t.Run(stage.name, func(t *testing.T) {
			_, recDel := run(t, baseSQL+stage.pipe)
			_, fileDel := run(t, `cat rows.txt`+stage.pipe)
			if len(recDel) != stage.wantRecs {
				t.Fatalf("record pipeline got %d deliveries, want %d", len(recDel), stage.wantRecs)
			}
			if (len(recDel) > 0) != (len(fileDel) > 0) {
				t.Fatalf("parity mismatch: record=%d file=%d", len(recDel), len(fileDel))
			}
			if stage.wantFiles >= 0 && len(fileDel) != stage.wantFiles && stage.wantFiles == 0 {
				t.Fatalf("file pipeline got %d deliveries, want 0", len(fileDel))
			}
		})
	}

	// Header line only through head -n 1 earns nothing.
	_, headerOnly := run(t, `sqlite3 -readonly -header "$db/records.db" "SELECT message_id, body FROM messages" | head -n 1`)
	if len(headerOnly) != 0 {
		t.Fatalf("header-only pipeline earned %d deliveries", len(headerOnly))
	}
}
