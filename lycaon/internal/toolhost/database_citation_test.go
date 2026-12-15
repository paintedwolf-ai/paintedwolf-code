package toolhost

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/session/closeoutevidence"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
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
