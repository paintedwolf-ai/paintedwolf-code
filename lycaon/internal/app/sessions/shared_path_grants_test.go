package sessions_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type i6Checkpoints struct {
	hitl.CheckpointManager
	gate       *settings.RuleApprovalGate
	selectRung hitl.ApprovalOptionRung
	cardCount  int
}

func (c *i6Checkpoints) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.Decision, error) {
	c.cardCount++
	if req.ApprovalPlan != nil {
		for _, opt := range req.ApprovalPlan.Options {
			if opt.Rung != c.selectRung {
				continue
			}
			for _, delta := range opt.Authority {
				if delta.Kind == hitl.AuthorityGenericGrant && delta.Grant != nil {
					if _, err := c.gate.ApplyGrant(*delta.Grant); err != nil {
						return nil, err
					}
				}
			}
			return &hitl.Decision{
				CheckpointID: "chk-i6",
				Status:       hitl.DecisionStatusApproved,
				OptionID:     opt.ID,
			}, nil
		}
	}
	return &hitl.Decision{CheckpointID: "chk-i6", Status: hitl.DecisionStatusApproved}, nil
}

func (c *i6Checkpoints) WaitForDecision(_ context.Context, _ string) (*hitl.Decision, error) {
	return &hitl.Decision{CheckpointID: "chk-i6", Status: hitl.DecisionStatusApproved}, nil
}

// TestUA04_I6_NativeAndCommandWriteCardsShareGrants verifies Invariant I6:
//   - Approve on a native write card, then run a command writing the same place: no card.
//   - Approve on a command write card, then run a native write to the same place: no card.
func TestUA04_I6_NativeAndCommandWriteCardsShareGrants(t *testing.T) {
	admissiontest.Enable(t)

	for _, rung := range []hitl.ApprovalOptionRung{hitl.ApprovalRungChat, hitl.ApprovalRungDevice} {
		t.Run("native_to_command/"+string(rung), func(t *testing.T) {
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "NewApprovalStoreAt", err)
			ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)

			projectDir := pathgrant.Canonical(t.TempDir())
			outsideDir := pathgrant.Canonical(t.TempDir())
			targetFile := filepath.Join(outsideDir, "shared.txt")
			testutil.FailErr(t, "seed target", os.WriteFile(targetFile, []byte("seed"), 0o600))

			chatID := "chat-n2c-" + string(rung)
			projectID := "proj-n2c"

			// 1. Evaluate a native write to targetFile -> must ask.
			nativeAction := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{
					Tool:              "write",
					Files:             []string{targetFile},
					ResolvedFiles:     []string{targetFile},
					NativePathTargets: []hitl.NativePathTarget{{Path: targetFile, Write: true}},
				},
				Scope: hitl.ActionScope{
					SessionID:     chatID,
					RootSessionID: chatID,
					ProjectID:     projectID,
					ProjectDir:    projectDir,
				},
				Execution: hitl.ActionExecution{
					Contained: hitl.ContainedForRequest(confine.Request{Roots: []string{projectDir}}),
				},
			}
			evalRes, err := ruleGate.Evaluate(t.Context(), nativeAction)
			testutil.FailErr(t, "Evaluate native write", err)
			if !evalRes.RequiresApproval {
				t.Fatalf("expected native write to %s to require approval before grant", targetFile)
			}

			// Approve the matching rung offer on the native write card.
			offers := ruleGate.GrantOffers(nativeAction, evalRes)
			var chosen *hitl.ApprovalGrantOffer
			for i := range offers {
				if offers[i].Rung == rung {
					chosen = &offers[i]
					break
				}
			}
			if chosen == nil {
				t.Fatalf("no native write grant offer for rung %s in %+v", rung, offers)
			}
			_, err = ruleGate.ApplyGrant(chosen.Grant)
			testutil.FailErr(t, "ApplyGrant native write", err)

			// 2. Command writing the same place: broker must authorize with ZERO cards,
			// and the boundary built from PathGrants(chatID, projectID) must allow write.
			writeRT := approvalstate.NewSandboxPathGrantRuntime()
			readRT := approvalstate.NewSandboxPathGrantRuntime()
			writeRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
			readRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)
			chks := &i6Checkpoints{gate: ruleGate, selectRung: rung}
			broker := &session.WriteRootCheckpointBroker{
				Checkpoints: chks,
				Runtime:     writeRT,
				ReadRuntime: readRT,
				Authority:   ruleGate,
				Posture:     func(string) gate.Posture { return gate.PostureStrict },
			}
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID:         chatID,
				ProjectID:         projectID,
				ProjectDir:        projectDir,
				ToolCallID:        "call-cmd-after-native",
				Command:           "echo hi > " + targetFile,
				ProposedWriteRoot: targetFile,
			})
			testutil.FailErr(t, "broker.Authorize after native write grant", err)
			if !res.Authorized {
				t.Fatalf("command write to %s was not authorized after native write grant: %+v", targetFile, res)
			}
			if chks.cardCount != 0 {
				t.Fatalf("command write raised %d card(s) after native write approval, want 0", chks.cardCount)
			}

			req := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
				ProjectID:  projectID,
				Roots:      []string{projectDir},
				PathGrants: ruleGate.PathGrants(chatID, projectID),
			})
			c, ok := confine.ConfinementFor(req, "i6_test")
			if ok && c != nil {
				if !confine.BoundaryOf(c).Filesystem.Verdict(confine.AccessWrite, targetFile).Allowed {
					t.Fatalf("command boundary denied write to %s after native write approval", targetFile)
				}
			}
		})

		t.Run("command_to_native/"+string(rung), func(t *testing.T) {
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "NewApprovalStoreAt", err)
			ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)

			projectDir := pathgrant.Canonical(t.TempDir())
			outsideDir := pathgrant.Canonical(t.TempDir())
			targetFile := filepath.Join(outsideDir, "from-cmd.txt")

			chatID := "chat-c2n-" + string(rung)
			projectID := "proj-c2n"

			// 1. Approve on a command write-root card for outsideDir.
			writeRT := approvalstate.NewSandboxPathGrantRuntime()
			readRT := approvalstate.NewSandboxPathGrantRuntime()
			writeRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
			readRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)
			chks := &i6Checkpoints{gate: ruleGate, selectRung: rung}
			broker := &session.WriteRootCheckpointBroker{
				Checkpoints: chks,
				Runtime:     writeRT,
				ReadRuntime: readRT,
				Authority:   ruleGate,
				Posture:     func(string) gate.Posture { return gate.PostureStrict },
			}
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID:         chatID,
				ProjectID:         projectID,
				ProjectDir:        projectDir,
				ToolCallID:        "call-cmd-write",
				Command:           "touch " + targetFile,
				ProposedWriteRoot: outsideDir,
			})
			testutil.FailErr(t, "broker.Authorize command write", err)
			if !res.Authorized || chks.cardCount != 1 {
				t.Fatalf("command write expected 1 card and authorization, got authorized=%v cards=%d", res.Authorized, chks.cardCount)
			}

			// 2. Native write to targetFile inside outsideDir: gate must require NO card,
			// and projectpaths.ResolveWrite using PathGrants(chatID, projectID) must succeed.
			grants := ruleGate.PathGrants(chatID, projectID)
			req := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
				ProjectID:  projectID,
				Roots:      []string{projectDir},
				PathGrants: grants,
			})
			nativeAction := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{
					Tool:              "write",
					Files:             []string{targetFile},
					ResolvedFiles:     []string{targetFile},
					NativePathTargets: []hitl.NativePathTarget{{Path: targetFile, Write: true}},
				},
				Scope: hitl.ActionScope{
					SessionID:         chatID,
					RootSessionID:     chatID,
					ProjectID:         projectID,
					ProjectDir:        projectDir,
					GrantedWriteRoots: req.GrantedWriteRoots,
				},
				Execution: hitl.ActionExecution{
					Contained: hitl.ContainedForRequest(req),
				},
			}
			evalRes, err := ruleGate.Evaluate(t.Context(), nativeAction)
			testutil.FailErr(t, "Evaluate native write after command grant", err)
			if evalRes.RequiresApproval {
				t.Fatalf("native write to %s raised a card after command write approval: %+v", targetFile, evalRes)
			}

			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: chatID, ProjectID: projectID},
				Source: tools.InvocationSource{
					Roots:        []projectroot.RootRef{{ID: "proj", Path: projectDir, IsPrimary: true}},
					ActiveRootID: "proj",
				},
				Files: tools.InvocationFiles{
					PathGrants:        grants,
					PathGrantsSource:  ruleGate.PathGrants,
					GrantedWriteRoots: req.GrantedWriteRoots,
				},
			}
			if _, err := projectpaths.ResolveWrite(t.Context(), nil, tctx, targetFile); err != nil {
				t.Fatalf("projectpaths.ResolveWrite(%s) failed after command write approval: %v", targetFile, err)
			}
		})
	}
}
