package toolhost

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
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
	ledger, err := sessions.Evidence.LoadLedger(ctx, f.Session)
	testutil.FailErr(t, "load delivered evidence", err)
	roots := evidence.CitationRoots{ProjectDir: f.Dir}
	if !strings.HasPrefix(handle, "command#") || ledger.Handles[handle].SourceDelivery != nil || len(ledger.ByPath["source.go"]) != 0 {
		t.Fatalf("query minted unexpected authority for handle %s", handle)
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
