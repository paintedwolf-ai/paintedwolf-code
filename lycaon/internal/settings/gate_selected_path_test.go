package settings_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFilesystemOffersAndPlansPreserveTheSelectedOperand(t *testing.T) {
	for _, test := range []struct {
		tool   string
		write  bool
		access pathgrant.Access
	}{
		{"write", false, pathgrant.AccessRead},
		{"read", true, pathgrant.AccessWrite},
	} {
		t.Run(string(test.access), func(t *testing.T) {
			project := t.TempDir()
			inside := filepath.Join(project, "local")
			crossing := filepath.Join(outsideScratchDir(t), "remote")
			action := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{
					Tool: test.tool, Files: []string{inside, crossing},
					NativePathTargets: []hitl.NativePathTarget{{Path: inside, Write: !test.write}, {Path: crossing, Write: test.write}},
				},
				Scope: hitl.ActionScope{ProjectDir: project, ProjectID: "project", SessionID: "session"},
			}
			result, offers := filesystemCard(t, action)
			for _, ladder := range [][]hitl.ApprovalGrantOffer{offers, nil} {
				req := hitl.CheckpointRequest{ProposedAction: &action, Decision: result.Decision, GrantOffers: ladder}
				plan, err := hitl.CompileCheckpointApprovalPlan(req)
				testutil.FailErr(t, "compile filesystem plan", err)
				if len(plan.PathSubjects) != 1 || plan.PathSubjects[0].Path != pathgrant.Canonical(crossing) || plan.PathSubjects[0].Access != test.access {
					t.Fatalf("unexpected subjects %+v", plan.PathSubjects)
				}
				for _, option := range plan.Options {
					for _, delta := range option.Authority {
						if delta.Grant == nil {
							continue
						}
						if p := delta.Grant.Predicate.Path; p != nil && (p.Access != test.access || p.Path != pathgrant.Canonical(crossing)) {
							t.Fatalf("unexpected grant %+v", p)
						}
					}
				}
			}
			action.Invocation.NativePathTargets[1].Write = !test.write
			req := hitl.CheckpointRequest{ProposedAction: &action, Decision: result.Decision, GrantOffers: offers}
			if _, err := hitl.CompileCheckpointApprovalPlan(req); err == nil {
				t.Fatal("selected path changed access during review")
			}
			action.Invocation.NativePathTargets = nil
			action.Invocation.Files = []string{inside}
			if _, err := hitl.CompileCheckpointApprovalPlan(req); err == nil {
				t.Fatal("selected path left the review")
			}
		})
	}
}
