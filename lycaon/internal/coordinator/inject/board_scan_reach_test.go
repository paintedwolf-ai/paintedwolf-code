package inject_test

import (
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func scanLimitedSnapshot() api.BoardSnapshot {
	return api.BoardSnapshot{
		PackContentHash: "h-scan-reach",
		Scans: &api.BoardScansSlice{
			CurrentAssessment: &api.BoardScanSummary{
				AssessmentID:   "pass-reach-1",
				WarningSummary: []api.ScanWarningSummary{{Kind: api.ScanWarningKind("timed_out"), Count: 1}},
			},
		},
	}
}

func makeBoardScanReader(t *testing.T, mutate func(p *sandbox.ToolProfile), active string, refs ...projectroot.RootRef) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	for i := range profiles {
		if profiles[i].ID == prompts.CoordinatorProfileID && mutate != nil {
			mutate(&profiles[i])
		}
	}
	r, err := prompts.NewReader(prompts.HostFacts{
		Profiles:       profiles,
		RootCount:      len(refs),
		FolderDatabase: len(refs) > 0,
		HasGit:         true,
		SessionMode:    "agent",
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader", err)
	rows, _ := prompts.WorkspaceRootRows(refs, active)
	for i, ref := range refs {
		rows[i]["database_root_generation"] = int64(1)
		rows[i]["database_candidate"] = prompts.DatabaseCandidate{
			FolderBinding: prompts.BindFolder(ref, r.ProfileID()), Operand: "$db/" + ref.Label + ".db", Records: "$db/records.db", RootGeneration: 1,
		}
	}
	return r.WithWorkspaceRoots(rows)
}

// The board reports the active root's scans, so its scan_coverage command names
// that root's database, and only to a reader who may run it.
func TestBoardScanCoverageCommandFollowsTheReader(t *testing.T) {
	app := projectroot.RootRef{ID: "root-app", Label: "app", Variable: "ROOT_APP", Path: "/work/app"}
	docs := projectroot.RootRef{ID: "root-docs", Label: "docs", Variable: "ROOT_DOCS", Path: "/work/docs"}
	renderer := promptstest.InjectRenderer(t)
	for _, tc := range []struct {
		name   string
		active string
		mutate func(*sandbox.ToolProfile)
		want   string
	}{
		{name: "first folder active", active: app.ID, want: "$db/app.db"},
		{name: "second folder active", active: docs.ID, want: "$db/docs.db"},
		{name: "no active folder"},
		{name: "root records withheld", active: app.ID, mutate: func(p *sandbox.ToolProfile) {
			p.Records = []recordrelations.Kind{recordrelations.SessionKind}
		}},
		{name: "scan records outside the command scope", active: app.ID, mutate: func(p *sandbox.ToolProfile) {
			p.Records = []recordrelations.Kind{recordrelations.RootKind}
			p.CommandScope = recordrelations.CommandScopeRecords
			p.RootRelations = []string{"workspace"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := makeBoardScanReader(t, tc.mutate, tc.active, app, docs)
			if !reader.CanReachProgram("sqlite3") {
				t.Fatal("reader cannot run sqlite3")
			}
			now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
			data := inject.BuildBoardInjectData(reader, scanLimitedSnapshot(), packboard.InjectScopeFull, false, false, now)
			if (data.ScanCoverageQuery != "") != (tc.want != "") || !strings.Contains(data.ScanCoverageQuery, tc.want) {
				t.Fatalf("scan coverage command = %q, want it over %q", data.ScanCoverageQuery, tc.want)
			}
			block, err := inject.RenderBoardOrientationInject(t.Context(), renderer, reader, "sess", scanLimitedSnapshot(), packboard.InjectScopeFull, false, false, now)
			testutil.FailErr(t, "render the board", err)
			want := 0
			if tc.want != "" {
				want = 1
			}
			if got := strings.Count(block, "FROM scan_coverage"); got != want {
				t.Fatalf("board gives the command %d times, want %d:\n%s", got, want, block)
			}
		})
	}
}
