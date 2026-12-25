package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/portablepython"
	projectmodel "github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// pythonWriteHolder is who holds the text of a file that Python writes.
type pythonWriteHolder string

const (
	heldByDisk     pythonWriteHolder = "file on disk"
	heldByDocument pythonWriteHolder = "document without a window"
	heldByWindow   pythonWriteHolder = "document open in a window"
)

// pythonWriteDecisions scripts what the host decides about one write.
type pythonWriteDecisions struct {
	review, progress error
}

type pythonWriteOutcome struct {
	Clean      bool
	Text       string
	Reviewed   []wire.ApprovalFileChange
	Progressed int
}

// Who holds a file's text does not change who decides about a write to it: the
// same review and the same progress check, with the same evidence. A refusal is
// final: a later program neither writes the change nor asks about it again.
func TestPythonWritesPassOneReviewRoute(t *testing.T) {
	useStagedPythonImageInTestApp(t)
	if _, err := documentcore.Binary(); err != nil {
		t.Skipf("pw-document-core not configured (%v); run through ./task or set LYCAON_DOCUMENT_CORE_BINARY", err)
	}
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "py-api-reopen-token")
	stagePythonFixtureWritePaths(t, "**")
	configtest.Overlay(t, map[config.Rel]string{config.DistroMCP: "providers: []\n"})

	// An ordinary file and one of each kind of file that agents read as policy.
	paths, surfaces := []string{"notes.txt"}, map[string]bool{}
	for _, location := range protectedpath.AgentPolicyLocations() {
		if surfaces[location.Surface] {
			continue
		}
		surfaces[location.Surface] = true
		switch {
		case location.Name != "":
			paths = append(paths, path.Join("nested", location.Name))
		case location.Dir != "":
			paths = append(paths, path.Join(location.Dir, "sample", "SKILL.md"))
		default:
			paths = append(paths, location.File)
		}
	}
	const before, after = "{}\n", "{ }\n"
	seed := func() string {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "resolve project", err)
		for _, rel := range paths {
			file := filepath.Join(dir, filepath.FromSlash(rel))
			testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(file), 0o755))
			testutil.FailErr(t, "seed "+rel, os.WriteFile(file, []byte(before), 0o644))
		}
		return dir
	}

	appInst, err := Build(t.Context(), configuration.Config{
		DBPath: filepath.Join(t.TempDir(), "app.db"), ListenAddr: "127.0.0.1:0", ConfigRoot: configlayout.FindModuleRoot(),
		TestMCPGlobalOverridePath: filepath.Join(t.TempDir(), "mcp-override.yaml"),
	})
	testutil.FailErr(t, "app.Build", err)
	defer func() { _ = appInst.Close() }()
	ts := httptest.NewServer(appInst.Server)
	defer ts.Close()
	service := appInst.Server.Sources.Workspace.Watch.EditorDocuments
	calls := 0

	write := func(t *testing.T, dir string, project *wire.Project, sessionID, rel string, holder pythonWriteHolder, decide pythonWriteDecisions) pythonWriteOutcome {
		t.Helper()
		documents := editorDocumentsAdapter{service: service}
		rootID := project.Roots[0].ID
		var out pythonWriteOutcome
		calls++
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{
				ProjectID: project.ID, SessionID: sessionID, RootSessionID: sessionID,
				Agent: "coordinator", UserTurn: 1, ToolCallID: "call-" + strconv.Itoa(calls),
			},
			Source: tools.InvocationSource{
				SourceWorkspaceKind: wire.SourceWorkspaceKindProject, ProjectSourceBranch: sourcebranch.Trunk, ActiveRootID: rootID,
				SourceLedger: appInst.Server.Sources.Workspace.SourceLedger,
				Roots:        []projectroot.RootRef{{ID: rootID, Label: "main", Path: dir}},
			},
		}
		if holder != heldByDisk {
			tc.Source.EditorDocuments = documents
		}
		if holder == heldByWindow {
			opened := &projectmodel.Project{ID: project.ID, Roots: []projectmodel.Root{{ID: rootID, ProjectID: project.ID, Path: dir, IsPrimary: true}}}
			_, err := service.Open(t.Context(), opened, rel, rootID, "", "window", nil)
			testutil.FailErr(t, "open "+rel, err)
		}
		tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			for _, change := range changes {
				if change.Path != filepath.Join(dir, filepath.FromSlash(rel)) {
					t.Errorf("review names %s, want only %s", change.Path, rel)
				}
				change.Preview.RootID = ""
				out.Reviewed = append(out.Reviewed, change.Preview)
			}
			return decide.review
		}
		tc.Effects.CheckMutationProgress = func(_ context.Context, gotRoot, gotPath string) error {
			if gotRoot != rootID || gotPath != filepath.Join(dir, filepath.FromSlash(rel)) {
				t.Errorf("progress names %s %s, want only %s", gotRoot, gotPath, rel)
			}
			out.Progressed++
			return decide.progress
		}
		raw, err := appInst.ToolRegistry.Run(t.Context(), "python", map[string]any{
			"code": "open(" + strconv.Quote(rel) + ", 'w').write(" + strconv.Quote(after) + ")",
		}, tc)
		if err == nil {
			var response portablepython.ToolResponse
			testutil.FailErr(t, "decode response", json.Unmarshal([]byte(raw), &response))
			out.Clean = response.CleanCompletion && response.Settlement != nil && response.Settlement.CleanCompletion
		}
		content, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		testutil.FailErr(t, "read result", err)
		out.Text = string(content)
		if holder != heldByDisk {
			document, ok, err := documents.OpenDocument(t.Context(), project.ID, sourcebranch.Trunk, rootID, rel)
			testutil.FailErr(t, "read document", err)
			if !ok || document.Text != out.Text {
				t.Errorf("document holds %q, file %q", document.Text, out.Text)
			}
		}
		return out
	}

	refused := errors.New("refused")
	for _, decision := range []struct {
		name   string
		decide pythonWriteDecisions
	}{
		{"review refused", pythonWriteDecisions{review: refused}},
		{"progress refused", pythonWriteDecisions{progress: refused}},
		{"approved", pythonWriteDecisions{}},
	} {
		t.Run(decision.name, func(t *testing.T) {
			outcomes := map[pythonWriteHolder]map[string]pythonWriteOutcome{}
			landed, want := decision.decide == (pythonWriteDecisions{}), before
			if landed {
				want = after
			}
			for _, holder := range []pythonWriteHolder{heldByDisk, heldByDocument, heldByWindow} {
				dir := seed()
				project := mustCreateProjectHTTP(t, ts.URL, dir)
				session := mustCreateBuildSessionHTTP(t, ts.URL, project.ID)
				outcomes[holder] = map[string]pythonWriteOutcome{}
				for _, rel := range paths {
					got := write(t, dir, &project, session.ID, rel, holder, decision.decide)
					outcomes[holder][rel] = got
					if got.Text != want || got.Clean != landed || got.Progressed == 0 || (len(got.Reviewed) == 0) != (decision.decide.progress != nil) {
						t.Errorf("%s, %s: %+v", rel, holder, got)
					}
					if !reflect.DeepEqual(got, outcomes[heldByDisk][rel]) {
						t.Errorf("%s, %s: %+v, but %+v for a %s", rel, holder, got, outcomes[heldByDisk][rel], heldByDisk)
					}
				}
			}
		})
	}
}
