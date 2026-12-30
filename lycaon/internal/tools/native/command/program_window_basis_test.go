package command

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

type stubWindowSourceObserver struct {
	commits int
}

func (s *stubWindowSourceObserver) CommitDeliveredSource(context.Context, string, evidence.DeliveredSourceObservation) (string, error) {
	s.commits++
	return "read#1", nil
}

type stubWindowEditorDocs struct {
	tools.EditorDocuments
	doc        tools.EditorDocumentText
	remembered []tools.EditorDocumentText
}

func (s *stubWindowEditorDocs) OpenDocument(context.Context, string, sourcebranch.ID, string, string) (tools.EditorDocumentText, bool, error) {
	return s.doc, true, nil
}

func (s *stubWindowEditorDocs) RememberAgentRead(_ string, _ string, doc tools.EditorDocumentText) {
	s.remembered = append(s.remembered, doc)
}

func TestCommitProgramWindowsReadBasis(t *testing.T) {
	rootDir := t.TempDir()
	docText := "alpha\nbeta\ngamma\n"
	lines := toolkit.SplitLines(docText)
	fullBody := hostmarker.FormatNumberedLines(lines, 1)
	partialBody := hostmarker.FormatNumberedLines(lines[1:], 2)
	staleBody := hostmarker.FormatNumberedLines(toolkit.SplitLines("alpha\nold\ngamma\n"), 1)

	makeCase := func(w tools.ProgramWindow, delivered string) (*stubWindowEditorDocs, *stubWindowSourceObserver) {
		docs := &stubWindowEditorDocs{
			doc: tools.EditorDocumentText{
				ID:       "doc-1",
				Revision: 3,
				Text:     docText,
			},
		}
		obs := &stubWindowSourceObserver{}
		rt := &ProgramRuntime{SourceObserver: obs}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{
				ProjectID: "proj-1",
				SessionID: "sess-1",
			},
			Source: tools.InvocationSource{
				ActiveRootID:        "root-1",
				SourceWorkspaceKind: api.SourceWorkspaceKindProject,
				Roots: []projectroot.RootRef{
					{ID: "root-1", Path: rootDir},
				},
				EditorDocuments: docs,
			},
			Effects: tools.InvocationEffects{
				Out: &tools.ToolInvocationOut{},
			},
		}
		windows := &tools.ProgramWindows{}
		ctx := tools.WithProgramWindows(t.Context(), windows)
		tools.RecordProgramWindow(ctx, w)
		run := &programRun{
			tc:            tc,
			parentReceipt: "resp-1",
			windows:       windows,
		}
		commitProgramWindows(ctx, rt.SourceObserver, run, "prog-1", "output:program:prog-1:stdout", []deliveredOutputPart{{data: []byte(delivered)}})
		return docs, obs
	}

	encodedFull, err := literaljson.Marshal(fullBody)
	if err != nil {
		t.Fatalf("marshal full body: %v", err)
	}
	encodedPartial, err := literaljson.Marshal(partialBody)
	if err != nil {
		t.Fatalf("marshal partial body: %v", err)
	}
	encodedStale, err := literaljson.Marshal(staleBody)
	if err != nil {
		t.Fatalf("marshal stale body: %v", err)
	}

	// 1. Positive: exact whole shared-document window delivered to model -> credits read basis.
	docs, obs := makeCase(tools.ProgramWindow{
		Path:             "target.txt",
		RootID:           "root-1",
		ScopeRel:         "target.txt",
		DocumentID:       "doc-1",
		DocumentRevision: 3,
		StartLine:        1,
		EndLine:          len(lines),
		Body:             fullBody,
	}, `{"body":`+string(encodedFull)+`}`)
	if obs.commits != 1 {
		t.Fatalf("expected 1 delivered source commit, got %d", obs.commits)
	}
	if len(docs.remembered) != 1 || docs.remembered[0].ID != "doc-1" || docs.remembered[0].Revision != 3 {
		t.Fatalf("expected RememberAgentRead for doc-1 rev 3, got %+v", docs.remembered)
	}

	// 2. Negative: partial window (StartLine=2) -> must NOT credit read basis.
	docs, _ = makeCase(tools.ProgramWindow{
		Path:             "target.txt",
		RootID:           "root-1",
		ScopeRel:         "target.txt",
		DocumentID:       "doc-1",
		DocumentRevision: 3,
		StartLine:        2,
		EndLine:          len(lines),
		Body:             partialBody,
	}, `{"body":`+string(encodedPartial)+`}`)
	if len(docs.remembered) != 0 {
		t.Fatalf("partial window must not credit read basis, got %+v", docs.remembered)
	}

	// 3. Negative: clipped/screened output (encoded body absent from delivered parts) -> must NOT credit.
	docs, obs = makeCase(tools.ProgramWindow{
		Path:             "target.txt",
		RootID:           "root-1",
		ScopeRel:         "target.txt",
		DocumentID:       "doc-1",
		DocumentRevision: 3,
		StartLine:        1,
		EndLine:          len(lines),
		Body:             fullBody,
	}, `{"body":"clipped..."}`)
	if obs.commits != 0 || len(docs.remembered) != 0 {
		t.Fatalf("clipped output must not commit or credit read basis, commits=%d remembered=%+v", obs.commits, docs.remembered)
	}

	// 4. Negative: inline / unauthenticated window (empty RootID) -> must NOT credit.
	docs, _ = makeCase(tools.ProgramWindow{
		Path:             filepath.Base("target.txt"),
		RootID:           "",
		ScopeRel:         "target.txt",
		DocumentID:       "doc-1",
		DocumentRevision: 3,
		StartLine:        1,
		EndLine:          len(lines),
		Body:             fullBody,
	}, `{"body":`+string(encodedFull)+`}`)
	if len(docs.remembered) != 0 {
		t.Fatalf("unauthenticated window without RootID must not credit read basis, got %+v", docs.remembered)
	}

	// 5. Negative: stale content (delivered body differs from current open document text) -> must NOT credit.
	docs, _ = makeCase(tools.ProgramWindow{
		Path:             "target.txt",
		RootID:           "root-1",
		ScopeRel:         "target.txt",
		DocumentID:       "doc-1",
		DocumentRevision: 3,
		StartLine:        1,
		EndLine:          len(lines),
		Body:             staleBody,
	}, `{"body":`+string(encodedStale)+`}`)
	if len(docs.remembered) != 0 {
		t.Fatalf("stale content window must not credit read basis, got %+v", docs.remembered)
	}

	// 6. Negative: document replaced/reopened (different DocumentID with identical bytes) -> must NOT credit.
	docs, _ = makeCase(tools.ProgramWindow{
		Path:             "target.txt",
		RootID:           "root-1",
		ScopeRel:         "target.txt",
		DocumentID:       "doc-old",
		DocumentRevision: 3,
		StartLine:        1,
		EndLine:          len(lines),
		Body:             fullBody,
	}, `{"body":`+string(encodedFull)+`}`)
	if len(docs.remembered) != 0 {
		t.Fatalf("replaced/reopened document with different ID must not credit read basis, got %+v", docs.remembered)
	}

	// 7. Negative: revision bumped with otherwise equal bytes -> must NOT credit.
	docs, _ = makeCase(tools.ProgramWindow{
		Path:             "target.txt",
		RootID:           "root-1",
		ScopeRel:         "target.txt",
		DocumentID:       "doc-1",
		DocumentRevision: 2,
		StartLine:        1,
		EndLine:          len(lines),
		Body:             fullBody,
	}, `{"body":`+string(encodedFull)+`}`)
	if len(docs.remembered) != 0 {
		t.Fatalf("stale revision with identical bytes must not credit read basis, got %+v", docs.remembered)
	}
}

type failAfterReader struct {
	data []byte
	err  error
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestRetainScreenedOutputFailureReleasesQuotaAndClaim(t *testing.T) {
	runtime := &ProgramRuntime{
		Recorder:  invocation.NewSQLRecorder(testdbfixture.Open(t, "output-fail.db")),
		Blobs:     blobstore.Store{Root: t.TempDir()},
		Projector: captureprojection.New(&secretmatch.Matcher{}, nil),
	}
	account := runtime.sessionResources("session")
	account.limit = 1 << 20
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 32 << 20, State: 64 << 20})
	testutil.FailErr(t, "program memory", err)
	run := &programRun{memory: memory}
	run.root.Identity.ProgramID = "program-fail"

	// Non-limit mid-stream failure after spilling past the 4 KiB preview must close
	// the spill and return its session quota.
	readFault := errors.New("stream read fault")
	payload := bytes.Repeat([]byte("screened data\n"), 2048)
	spill, _, err := runtime.retainScreenedOutput(
		t.Context(), run,
		&failAfterReader{data: payload, err: readFault},
		"stdout", 1<<20, captureprojection.Scope{SessionID: "session"},
	)
	if spill != nil {
		_ = spill.Close()
		t.Fatalf("failed stream returned non-nil spill: %+v", spill)
	}
	if !errors.Is(err, readFault) {
		t.Fatalf("err = %v, want %v", err, readFault)
	}
	if account.spill != 0 {
		t.Fatalf("failed stream leaked %d bytes of session spill quota", account.spill)
	}

	// Valid contrast: a clean stream reserves spill quota until closed.
	run.root.Identity.ProgramID = "program-ok"
	cleanSpill, _, err := runtime.retainScreenedOutput(
		t.Context(), run,
		bytes.NewReader(payload),
		"stdout", 1<<20, captureprojection.Scope{SessionID: "session"},
	)
	testutil.FailErr(t, "retain clean stream", err)
	if cleanSpill == nil || account.spill == 0 {
		t.Fatalf("clean stream spill=%v quota=%d, want active reservation", cleanSpill, account.spill)
	}
	testutil.FailErr(t, "close clean spill", cleanSpill.Close())
	if account.spill != 0 {
		t.Fatalf("clean spill close leaked %d bytes of session spill quota", account.spill)
	}
}
