package editordoc

import (
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/debugretention/debugretentiontest"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/observability/cmddiag"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRetainedEditVersionFactsDoesNotSubstituteAnotherEditAuthor(t *testing.T) {
	f, ledger := newLedgerAgentFixture(t, map[string]string{"notes.txt": "initial\n"})
	d := f.open(t, "notes.txt")

	err := ledger.Record(t.Context(), sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: f.rootID, Path: "notes.txt"},
		ProjectID:      f.project.ID,
		FileID:         d.FileID,
		Op:             api.SourceChangeOpWrite,
		Origin:         api.SourceChangeOriginAgent,
		SessionID:      "session-other",
		ToolCallID:     "call-other",
		OperationID:    "op-other",
		After:          []byte("other edit\n"),
		AfterSize:      int64(len("other edit\n")),
	})
	testutil.FailErr(t, "record unrelated version", err)

	page, err := ledger.History.QueryFileVersions(t.Context(), f.project.ID, d.FileID, 10, 0)
	testutil.FailErr(t, "query recorded versions", err)
	if len(page.Versions) == 0 {
		t.Fatal("expected at least one recorded file version")
	}
	recorded := page.Versions[0]

	// Target edit's own version is absent: must return no version facts instead
	// of attributing the unrelated edit's author.
	missing := retainedEditVersionFacts(t.Context(), ledger.History, []editDiagRef{{
		projectID:   f.project.ID,
		fileID:      d.FileID,
		operationID: "op-missing",
		heldVerID:   "ver-missing",
		path:        "notes.txt",
	}})
	if len(missing) != 0 {
		t.Fatalf("missing version substituted unrelated author: %+v", missing)
	}

	// Matching version by caller operation key (not internal OperationID) is returned accurately.
	if recorded.OperationKey != "op-other" {
		t.Fatalf("recorded.OperationKey = %q, want %q", recorded.OperationKey, "op-other")
	}
	found := retainedEditVersionFacts(t.Context(), ledger.History, []editDiagRef{{
		projectID:   f.project.ID,
		fileID:      d.FileID,
		operationID: "op-other",
		path:        "notes.txt",
	}})
	if len(found) != 1 || found[0].VersionID != recorded.ID || found[0].EffectID != "op-other" || found[0].AuthorID != "call-other" {
		t.Fatalf("matched version = %+v, want VersionID %q, EffectID op-other, and author call-other", found, recorded.ID)
	}
}

func TestWEAEditWrongAuthorReportsPartlyMissingVersionWitness(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	baseObs := func() cmddiag.WEAObservation {
		return cmddiag.WEAObservation{
			SessionID:                 "11111111-2222-3333-4444-555555555555",
			ProjectID:                 "proj-1",
			InvocationID:              "call-1",
			Settled:                   true,
			VersionWitnessUnavailable: true,
			ReadBases: []cmddiag.WEAReadBasisFact{
				{ReadID: "r1", SessionID: "11111111-2222-3333-4444-555555555555", Path: "a.go", Revision: "1", Qualifying: true, Active: true},
				{ReadID: "r2", SessionID: "11111111-2222-3333-4444-555555555555", Path: "b.go", Revision: "1", Qualifying: true, Active: true},
			},
			EditEffects: []cmddiag.WEAEditEffectFact{
				{EffectID: "op-present", VersionID: "ver-1", SessionID: "11111111-2222-3333-4444-555555555555", Path: "a.go", Accepted: true, ReadBasisRevision: "1", CurrentRevision: "1", AuthorID: "call-1", AuthorKind: "agent"},
				{EffectID: "op-missing", VersionID: "ver-2", SessionID: "11111111-2222-3333-4444-555555555555", Path: "b.go", Accepted: true, ReadBasisRevision: "1", CurrentRevision: "1", AuthorID: "call-1", AuthorKind: "agent"},
			},
			FileVersions: []cmddiag.WEAFileVersionFact{
				{VersionID: "ver-1", EffectID: "op-present", SessionID: "11111111-2222-3333-4444-555555555555", Path: "a.go", AuthorID: "call-1", AuthorKind: "agent"},
			},
		}
	}

	findings := cmddiag.EvaluateWEA(baseObs(), now)
	var authorFinding *cmddiag.Finding
	for i := range findings {
		if findings[i].RuleID == cmddiag.RuleWEAEditWrongAuthor {
			authorFinding = &findings[i]
			break
		}
	}
	if authorFinding == nil || authorFinding.Disposition != cmddiag.DispositionIncomplete {
		t.Fatalf("partly missing version witness must emit incomplete, got %+v", findings)
	}
	if !slices.Equal(authorFinding.ExecutionIDs, []string{"op-missing"}) {
		t.Fatalf("incomplete execution IDs = %v, want [op-missing]", authorFinding.ExecutionIDs)
	}

	// Control: when both versions are present and match, no finding is emitted.
	complete := baseObs()
	complete.VersionWitnessUnavailable = false
	complete.FileVersions = append(complete.FileVersions, cmddiag.WEAFileVersionFact{
		VersionID: "ver-2", EffectID: "op-missing", SessionID: "11111111-2222-3333-4444-555555555555", Path: "b.go", AuthorID: "call-1", AuthorKind: "agent",
	})
	for _, f := range cmddiag.EvaluateWEA(complete, now) {
		if f.RuleID == cmddiag.RuleWEAEditWrongAuthor {
			t.Fatalf("complete matching versions emitted unexpected finding: %+v", f)
		}
	}
}

func TestObserveAcceptedAgentEditsWEAOwningReadWitnessAndDisabledZeroAlloc(t *testing.T) {
	svc := &AgentService{}
	doc := &Document{
		ID:       "doc-1",
		Path:     "internal/app/service.go",
		Revision: 6,
	}
	doc.authorship = authorshipContext{sessionID: "11111111-2222-3333-4444-555555555555", toolCallID: "call-1"}
	batch := []*agentAcceptance{
		{
			input: AgentEdit{
				ProjectID:        "proj-1",
				DocumentID:       "doc-1",
				ExpectedRevision: 3,
				OperationID:      "op-rebase-1",
				SessionID:        "11111111-2222-3333-4444-555555555555",
				ToolCallID:       "call-1",
			},
			document: doc,
			previous: 5, // Legitimate non-overlapping CRDT rebase from rev 3 -> rev 5 -> rev 6
		},
	}
	results := []*AgentEditResult{{Document: batch[0].document, Saved: true}}

	// 1. Disabled: 0 allocs/op.
	capture := debugretentiontest.NewCapture[cmddiag.Finding](t, debugpaths.KindCommandDiagnostics, cmddiag.Close)
	if svc.observeAcceptedAgentEditsWEA(batch, results) {
		t.Fatal("expected false when diagnostics disabled")
	}
	allocs := testing.AllocsPerRun(100, func() {
		_ = svc.observeAcceptedAgentEditsWEA(batch, results)
	})

	if allocs != 0 {
		t.Fatalf("disabled observeAcceptedAgentEditsWEA allocated %v allocs/op, want 0", allocs)
	}

	// 2. Enabled with NO owning read recorded -> incomplete (must NOT fabricate qualifying read).
	capture.Enable()

	if !svc.observeAcceptedAgentEditsWEA(batch, results) {
		t.Fatal("expected enabled observation to enqueue")
	}

	// 3. With real whole-document read recorded in a.agentReads -> 0 read-basis findings on clean CRDT rebase.
	svc.RememberAgentRead("proj-1", "11111111-2222-3333-4444-555555555555", "doc-1", 3)
	batchWithRead := []*agentAcceptance{
		{
			input: AgentEdit{
				ProjectID:        "proj-1",
				DocumentID:       "doc-1",
				ExpectedRevision: 3,
				OperationID:      "op-rebase-with-read",
				SessionID:        "11111111-2222-3333-4444-555555555555",
				ToolCallID:       "call-1",
			},
			document: batch[0].document,
			previous: 5,
		},
	}
	if !svc.observeAcceptedAgentEditsWEA(batchWithRead, results) {
		t.Fatal("expected rebase-with-read observation to enqueue")
	}

	// 4. A partial read, a program's own version, and neither of them.
	for _, tc := range []struct {
		operation string
		readAt    int64
		partial   bool
		pin       *ExecutionPin
	}{
		{operation: "op-partial-read", readAt: 3, partial: true},
		{operation: "op-program", readAt: 2, pin: &ExecutionPin{Revision: 3}},
		{operation: "op-other-revision", readAt: 2},
	} {
		svc := &AgentService{}
		if tc.partial {
			svc.RememberAgentReadBytes("proj-1", "11111111-2222-3333-4444-555555555555", "doc-1", tc.readAt, documentcore.ReadSource{ID: "doc-1", SHA256: "original", Representation: "utf8", Bytes: 9}, 0, 5)
		} else {
			svc.RememberAgentRead("proj-1", "11111111-2222-3333-4444-555555555555", "doc-1", tc.readAt)
		}
		if !svc.observeAcceptedAgentEditsWEA([]*agentAcceptance{{
			input: AgentEdit{
				ProjectID:        "proj-1",
				DocumentID:       "doc-1",
				ExpectedRevision: 3,
				OperationID:      tc.operation,
				SessionID:        "11111111-2222-3333-4444-555555555555",
				ToolCallID:       "call-1",
				Pin:              tc.pin,
			},
			document: batch[0].document,
			previous: 3,
		}}, results) {
			t.Fatalf("expected %s observation to enqueue", tc.operation)
		}
	}
	findings := capture.Read()
	findBy := func(scope string, rule cmddiag.RuleID) (cmddiag.Finding, bool) {
		for _, f := range findings {
			if f.ProgramID == scope && f.RuleID == rule {
				return f, true
			}
		}
		return cmddiag.Finding{}, false
	}

	if f, ok := findBy("op-rebase-1", cmddiag.RuleWEAEditStaleReadBasis); !ok || f.Disposition != cmddiag.DispositionIncomplete {
		t.Fatalf("missing read witness must emit incomplete, got %+v (all=%+v)", f, findings)
	}
	if f, ok := findBy("op-rebase-with-read", cmddiag.RuleWEAEditStaleReadBasis); ok {
		t.Fatalf("clean rebase with real whole read must emit 0 read-basis findings, got %+v", f)
	}
	if f, ok := findBy("op-rebase-with-read", cmddiag.RuleWEAEditWrongAuthor); !ok || f.Disposition != cmddiag.DispositionIncomplete {
		t.Fatalf("missing sourceledger version witness must emit incomplete (never self-confirm), got %+v", f)
	}
	if f, ok := findBy("op-program", cmddiag.RuleWEAEditStaleReadBasis); ok {
		t.Fatalf("a program's edit was made from the version it opened, got %+v", f)
	}
	for _, operation := range []string{"op-partial-read", "op-other-revision"} {
		if f, ok := findBy(operation, cmddiag.RuleWEAEditStaleReadBasis); !ok || f.Disposition != cmddiag.DispositionContradiction {
			t.Fatalf("%s replaced text its author had not read whole, got %+v", operation, f)
		}
	}
}
