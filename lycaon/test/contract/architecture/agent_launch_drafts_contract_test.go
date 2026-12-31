package contract

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/tools"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/toolfixture"
)

// agentProcessStarts start a process for an agent's call, or feed one input
// that can start a command. Each reads the tree from disk.
var agentProcessStarts = map[string]bool{
	"StartPipelineAsync": true, "StartPipeline": true, "StartPTY": true, "RunPTYCapture": true, "WritePTY": true,
}

// agentLaunchDraftExemptions name, by file and function, a start that needs no
// draft save and why.
var agentLaunchDraftExemptions = map[string]string{}

const gitLaunchBinder = "internal/tools/native/gitcmd/tree_forms.go bindLaunch"
const gitDraftSaver = "internal/tools/native/gitcmd/tree_forms.go saveWorktreeDrafts"

// Every agent tool function that starts a process saves the person's drafts
// first, so no door can be added that lets a process read text a native read
// would not serve.
func TestAgentProcessStartsSaveDraftsFirst(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	corp, err := contractcheck.LoadGoASTCorpus(filepath.Join(root, "lycaon"))
	contractcheck.FailErr(t, "load AST corpus", err)

	unused := map[string]bool{}
	for key := range agentLaunchDraftExemptions {
		unused[key] = true
	}
	var offences []string
	starts, gitBinders, gitSavers := 0, 0, 0
	for _, gf := range corp.Files() {
		rel := filepath.ToSlash(gf.Rel)
		if gf.IsTest || !strings.HasPrefix(rel, "internal/tools/") {
			continue
		}
		toolsName := importName(gf.AST, "github.com/lycaon/lycaon/internal/tools")
		for _, decl := range gf.AST.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			key := rel + " " + fn.Name.Name
			saved, started, gitLaunch := launchDraftCalls(fn, toolsName)
			if strings.HasPrefix(rel, "internal/tools/native/gitcmd/") {
				if gitLaunch != token.NoPos {
					gitBinders++
					if key != gitLaunchBinder {
						offences = append(offences, key+" admits a Git launch outside bindLaunch")
					}
				}
				if saved != token.NoPos {
					gitSavers++
					if key != gitDraftSaver {
						offences = append(offences, key+" saves drafts outside saveWorktreeDrafts")
					}
				}
			}
			for _, start := range started {
				starts++
				if _, exempt := agentLaunchDraftExemptions[key]; exempt {
					delete(unused, key)
					continue
				}
				if saved == token.NoPos || saved > start.pos {
					offences = append(offences, key+" calls "+start.name+" without saving drafts first")
				}
			}
		}
	}
	sort.Strings(offences)
	if len(offences) > 0 {
		t.Errorf("a process an agent starts reads the tree from disk, so its function calls tools.SaveLaunchDrafts "+
			"before the start (docs/files-live.md, the open document is the file):\n  %s", strings.Join(offences, "\n  "))
	}
	if starts == 0 || gitBinders != 1 || gitSavers != 1 {
		t.Errorf("the scan found %d process starts, %d Git launch binders and %d Git draft savers", starts, gitBinders, gitSavers)
	}
	for key := range unused {
		t.Errorf("exemption %q no longer matches a process start and should be deleted", key)
	}
}

type processStart struct {
	name string
	pos  token.Pos
}

// launchDraftCalls finds, in one function, the first draft save, every process
// start, and a Git launch admitted through owners.Launch.
func launchDraftCalls(fn *ast.FuncDecl, toolsName string) (saved token.Pos, started []processStart, gitLaunch token.Pos) {
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch {
		case sel.Sel.Name == "SaveLaunchDrafts":
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == toolsName && (saved == token.NoPos || call.Pos() < saved) {
				saved = call.Pos()
			}
		case agentProcessStarts[sel.Sel.Name]:
			started = append(started, processStart{name: sel.Sel.Name, pos: call.Pos()})
		case sel.Sel.Name == "Launch":
			if owner, ok := sel.X.(*ast.SelectorExpr); ok && owner.Sel.Name == "owners" {
				gitLaunch = call.Pos()
			}
		}
		return true
	})
	return saved, started, gitLaunch
}

func importName(file *ast.File, importPath string) string {
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil || path != importPath {
			continue
		}
		if spec.Name != nil && spec.Name.Name != "" {
			return spec.Name.Name
		}
		parts := strings.Split(path, "/")
		return parts[len(parts)-1]
	}
	return ""
}

type launchDraftSaveStub struct {
	save  func() error
	calls int
}

var _ tools.EditorDocuments = (*launchDraftSaveStub)(nil)

func (*launchDraftSaveStub) FreezeAgentReads(string, string) map[string]documentcore.ReadBasis {
	return nil
}
func (*launchDraftSaveStub) RememberAgentRead(string, string, tools.EditorDocumentText) {}
func (*launchDraftSaveStub) RememberAgentReadSpans(string, string, tools.EditorDocumentText, []documentcore.LineSpan) {
}
func (*launchDraftSaveStub) RememberAgentReadBytes(string, string, tools.EditorDocumentText, documentcore.ReadSource, int64, int64) {
}
func (*launchDraftSaveStub) AdvanceAgentRead(string, string, *tools.AgentReadBases, tools.EditorDocumentEdit, tools.EditorDocumentText) {
}
func (*launchDraftSaveStub) AgentReadBase(context.Context, string, string, string, *tools.AgentReadBases) (tools.EditorDocumentText, error) {
	return tools.EditorDocumentText{}, tools.ErrEditorReadRequired
}
func (*launchDraftSaveStub) PreviewAgentEdits(context.Context, string, []tools.EditorDocumentEdit) ([]tools.EditorDocumentPreview, error) {
	return nil, nil
}
func (*launchDraftSaveStub) OpenDocument(context.Context, string, sourcebranch.ID, string, string) (tools.EditorDocumentText, bool, error) {
	return tools.EditorDocumentText{}, false, nil
}
func (*launchDraftSaveStub) DraftFile(context.Context, string, string, int64) (tools.EditorDraftFile, error) {
	return tools.EditorDraftFile{}, nil
}
func (*launchDraftSaveStub) VisitUnsavedDocuments(context.Context, string, sourcebranch.ID, string, string, bool, func(tools.EditorDocumentState) error) error {
	return nil
}
func (*launchDraftSaveStub) DocumentRevisions(context.Context, string) (map[string]int64, error) {
	return nil, nil
}
func (*launchDraftSaveStub) FirstTextSince(context.Context, string, string, int64, string) (int64, bool, error) {
	return 0, false, nil
}
func (*launchDraftSaveStub) RetainRevision(context.Context, string, string, int64) error { return nil }
func (*launchDraftSaveStub) SaveForAgentOperation(context.Context, string, sourcebranch.ID, string, string, bool, tools.EditorAgentCall) error {
	return nil
}
func (*launchDraftSaveStub) DirtyDocuments(context.Context, string, sourcebranch.ID) ([]tools.EditorDocumentPath, error) {
	return nil, nil
}
func (*launchDraftSaveStub) VisitAgentPublications(context.Context, string, sourcebranch.ID, string, int, string, func(tools.EditorDocumentPublicationCandidate) error) error {
	return nil
}
func (*launchDraftSaveStub) ApplyAgentEdit(context.Context, string, tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
}
func (*launchDraftSaveStub) ApplyAgentEdits(context.Context, string, []tools.EditorDocumentEdit) ([]tools.EditorDocumentApplied, error) {
	return nil, nil
}

func (s *launchDraftSaveStub) SaveForAgentLaunch(_ context.Context, _ string, _ sourcebranch.ID, _ tools.EditorAgentCall, _ func(string, int64) bool) (tools.EditorLaunchSave, error) {
	s.calls++
	if s.save != nil {
		if err := s.save(); err != nil {
			return tools.EditorLaunchSave{}, err
		}
	}
	return tools.EditorLaunchSave{Published: true}, nil
}

// Starting an external process through the command tool must fail without
// starting a process when saving drafts fails, and must expose the newly saved
// bytes to the started process when saving succeeds.
func TestAgentProcessStartBehaviorRespectsLaunchDraftSave(t *testing.T) {
	t.Run("failed save starts no process", func(t *testing.T) {
		fix := toolfixture.NewProgramFixture(t)
		root := t.TempDir()
		marker := filepath.Join(root, "ran.txt")
		docs := &launchDraftSaveStub{
			save: func() error { return errors.New("draft save failed") },
		}
		tc := tools.ToolContext{
			Source: tools.InvocationSource{
				ActiveRootID:        "r1",
				Roots:               []projectroot.RootRef{{ID: "r1", Path: root, Label: "app", IsPrimary: true}},
				ProjectSourceBranch: sourcebranch.Trunk,
				EditorDocuments:     docs,
			},
		}
		out, err := fix.Invoke(t, `/bin/sh -c 'echo started > ran.txt'`, tc)
		if err == nil && out.Status == 0 && out.Refusal == nil {
			t.Fatalf("expected process start to fail when draft save fails, got %+v", out)
		}
		reportsSaveErr := (err != nil && strings.Contains(err.Error(), "draft save failed")) ||
			(out.Refusal != nil && strings.Contains(fmt.Sprintf("%+v", out.Refusal), "draft save failed")) ||
			strings.Contains(out.Stderr, "draft save failed")
		if !reportsSaveErr {
			t.Fatalf("failure did not report draft save error: err=%v status=%d stderr=%q refusal=%+v", err, out.Status, out.Stderr, out.Refusal)
		}
		if docs.calls != 1 {
			t.Fatalf("SaveForAgentLaunch calls = %d, want 1", docs.calls)
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("process started despite failed draft save (marker stat err = %v)", statErr)
		}
	})

	t.Run("good save starts a process seeing the new bytes", func(t *testing.T) {
		fix := toolfixture.NewProgramFixture(t)
		root := t.TempDir()
		draftPath := filepath.Join(root, "draft.txt")
		contractcheck.FailErr(t, "seed stale draft file", os.WriteFile(draftPath, []byte("stale-bytes\n"), 0o644))
		docs := &launchDraftSaveStub{
			save: func() error {
				return os.WriteFile(draftPath, []byte("saved-draft-bytes\n"), 0o644)
			},
		}
		tc := tools.ToolContext{
			Source: tools.InvocationSource{
				ActiveRootID:        "r1",
				Roots:               []projectroot.RootRef{{ID: "r1", Path: root, Label: "app", IsPrimary: true}},
				ProjectSourceBranch: sourcebranch.Trunk,
				EditorDocuments:     docs,
			},
		}
		out, err := fix.Invoke(t, `/bin/sh -c 'cat draft.txt'`, tc)
		contractcheck.FailErr(t, "invoke command after good draft save", err)
		if out.Status != 0 || out.Refusal != nil {
			t.Fatalf("command failed after good draft save: %+v", out)
		}
		if docs.calls != 1 {
			t.Fatalf("SaveForAgentLaunch calls = %d, want 1", docs.calls)
		}
		if got := strings.TrimSpace(out.Stdout); got != "saved-draft-bytes" {
			t.Fatalf("started process observed %q, want %q", got, "saved-draft-bytes")
		}
	})
}
