package promptloop

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

// A delivered page capture becomes the project's cover once, under the ID the
// stored row names; a capture that was refused, or annotates a measurement,
// does not, and a cover that cannot be bound leaves the result as it is.
func TestDeliveredCaptureBecomesTheCover(t *testing.T) {
	for _, tc := range []struct {
		name, tool, content string
		bind                error
		want                int
	}{
		{"capture", "capture_page", `{"mime":"image/png"}`, nil, 1},
		{"bind fails", "capture_page", `{"mime":"image/png"}`, errors.New("cover bind failed"), 1},
		{"measurement", "measure_page", `{"mime":"image/png"}`, nil, 0},
		{"refused", "capture_page", `{"meta":{"` + strings.Repeat("k", 8<<10) + `":1}}`, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := visual.NewMemoryStore()
			var covers []string
			harness := newRowHarness(t, settings.MinToolResultBytes, func(deps *PromptLoopDeps) {
				deps.Tools.VisualStore = store
				deps.Context.RootSessionID = func(context.Context, string) string { return "root-1" }
				deps.Tools.DesignateProjectCover = func(_ context.Context, projectID, rootSessionID, artifactID string) error {
					covers = append(covers, projectID+"/"+rootSessionID+"/"+artifactID)
					return tc.bind
				}
			})
			out := harness.outcome(t, tc.tool, tc.content, api.MessageOriginTool, toolCaptures{visual: &tools.VisualCapture{
				Bytes: visual.TestPNG1x1Bytes(), Mime: "image/png", Source: api.VisualArtifactSourceCapture,
				Caption: "board", Perceive: true, Projected: true,
			}})
			_, err := harness.commit(t, &out, false)
			testutil.FailErr(t, "commit the capture", err)
			items, err := store.ListTree(t.Context(), "root-1")
			testutil.FailErr(t, "list the captures", err)
			if len(items) != 1 || len(covers) != tc.want {
				t.Fatalf("captures=%d covers=%v", len(items), covers)
			}
			row := harness.rows[0]
			if tc.name == "refused" {
				return
			}
			if row.ToolResult.Visual == nil || row.ToolResult.Outcome == api.ToolResultOutcomeRejected ||
				!strings.HasPrefix(row.Content, "["+tc.tool+"#1]\n"+`{"artifact_id":"`+row.ToolResult.Visual.ID+`"`) {
				t.Fatalf("the row does not lead with its artifact: %q", row.Content)
			}
			if tc.want == 1 && covers[0] != "row-project/root-1/"+row.ToolResult.Visual.ID {
				t.Fatalf("cover = %q", covers[0])
			}
		})
	}
}

func TestApplyToolResultSidecars_stampsArtifactIDForAskUser(t *testing.T) {
	store := visual.NewMemoryStore()
	tr := &api.ToolResult{Content: `{"mime":"image/png","caption":"Variant A"}`, ToolCallID: "call-stamp"}
	content := applyToolResultSidecars(
		context.Background(),
		store,
		"root-stamp",
		"root-stamp",
		"render_view",
		`{"mime":"image/png","caption":"Variant A"}`,
		tr,
		toolCaptures{visual: &tools.VisualCapture{
			Bytes:     visual.TestPNG1x1Bytes(),
			Mime:      "image/png",
			Source:    api.VisualArtifactSourceRender,
			Caption:   "Variant A",
			Perceive:  true,
			Projected: true,
		}},
	)
	if tr.Visual == nil || tr.Visual.ID == "" {
		t.Fatal("expected store visual id")
	}
	if !strings.Contains(content, `"artifact_id":"`+tr.Visual.ID+`"`) {
		t.Fatalf("content = %s want artifact_id %s", content, tr.Visual.ID)
	}
}
