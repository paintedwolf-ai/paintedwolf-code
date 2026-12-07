package session_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/grantedpath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type captureApproveCheckpoints struct {
	hitl.CheckpointManager
	mu         sync.Mutex
	plans      []*hitl.ApprovalPlan
	gate       *settings.RuleApprovalGate
	selectRung hitl.ApprovalOptionRung
}

func (c *captureApproveCheckpoints) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	c.mu.Lock()
	c.plans = append(c.plans, req.ApprovalPlan)
	c.mu.Unlock()
	var chosen hitl.ApprovalOption
	for _, opt := range req.ApprovalPlan.Options {
		if opt.Disabled {
			continue
		}
		if c.selectRung == "" || opt.Rung == c.selectRung {
			chosen = opt
			break
		}
	}
	if chosen.ID == "" {
		chosen = req.ApprovalPlan.Options[0]
	}
	for _, delta := range chosen.Authority {
		if delta.Kind != hitl.AuthorityGenericGrant || delta.Grant == nil {
			return nil, fmt.Errorf("unexpected non-generic_grant delta %q", delta.Kind)
		}
		g := *delta.Grant
		if !g.Granted() {
			g.GrantedByPersonID = testutil.HostOwner().ID
		}
		if _, err := c.gate.ApplyGrant(g); err != nil {
			return nil, err
		}
	}
	return &hitl.CheckpointResponse{
		CheckpointID: "cp-i8-" + chosen.ID,
		Status:       hitl.DecisionStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (c *captureApproveCheckpoints) PollCheckpoint(_ context.Context, id string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: id,
		Status:       hitl.DecisionStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (c *captureApproveCheckpoints) ApprovalReviewSuppressed(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}

func (c *captureApproveCheckpoints) SessionApprovalDenied(_ context.Context, _ string) (bool, error) {
	return false, nil
}

// TestI8EachBrokerInstallsExactlyOneGrantPerApproval verifies invariant I8:
// the write-root broker (chat and durable), the read-path broker, and native
// GrantedPathOffers each install exactly one generic_grant per approval,
// ListGrants returns it once, runtimes observe it, and revoking leaves nothing.
func TestI8EachBrokerInstallsExactlyOneGrantPerApproval(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	testutil.FailErr(t, "PutGlobal strict", store.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))

	ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	readRT := approvalstate.NewSandboxPathGrantRuntime()
	grantedRT := grantedpath.NewRuntime()
	writeRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
	readRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)
	grantedRT.SetPathGrantsSource(ruleGate.PathGrants)

	t.Run("write_root_broker_chat_and_durable", func(t *testing.T) {
		for _, rung := range []hitl.ApprovalOptionRung{hitl.ApprovalRungChat, hitl.ApprovalRungDevice} {
			t.Run(string(rung), func(t *testing.T) {
				targetDir := pathgrant.Canonical(filepath.Join(t.TempDir(), "wr-"+string(rung)))
				testutil.FailErr(t, "mkdir target", os.MkdirAll(targetDir, 0o755))
				chatID := "chat-wr-" + string(rung)
				chks := &captureApproveCheckpoints{gate: ruleGate, selectRung: rung}
				broker := &session.WriteRootCheckpointBroker{
					Checkpoints: chks,
					Runtime:     writeRT,
					ReadRuntime: readRT,
					Authority:   ruleGate,
					Posture:     func(string) gate.Posture { return gate.PostureStrict },
				}
				res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
					SessionID:         chatID,
					ProjectID:         "proj-i8",
					ProjectDir:        t.TempDir(),
					ToolCallID:        "call-wr-" + string(rung),
					Command:           "touch x",
					ProposedWriteRoot: targetDir,
				})
				testutil.FailErr(t, "Authorize write_root", err)
				if !res.Authorized {
					t.Fatalf("write_root not authorized: %+v", res)
				}
				if len(chks.plans) != 1 {
					t.Fatalf("plans = %d, want 1", len(chks.plans))
				}
				for _, opt := range chks.plans[0].Options {
					if opt.Kind != hitl.ApprovalOptionLease {
						continue
					}
					if len(opt.Authority) != 1 {
						t.Fatalf("option %s (%s) installed %d deltas, want 1: %+v", opt.ID, opt.Rung, len(opt.Authority), opt.Authority)
					}
					if opt.Authority[0].Kind != hitl.AuthorityGenericGrant {
						t.Fatalf("option %s delta kind = %s, want generic_grant", opt.ID, opt.Authority[0].Kind)
					}
					if opt.Authority[0].Grant.Predicate.Category != hitl.ApprovalGrantCategoryPath || opt.Authority[0].Grant.Predicate.Path == nil {
						t.Fatalf("option %s missing path predicate: %+v", opt.ID, opt.Authority[0].Grant.Predicate)
					}
				}
				var matched []hitl.ApprovalGrant
				for _, g := range ruleGate.ListGrants(chatID) {
					if g.Predicate.Path != nil && g.Predicate.Path.Path == targetDir {
						matched = append(matched, g)
					}
				}
				if len(matched) != 1 {
					t.Fatalf("ListGrants returned %d grants for %s, want 1: %+v", len(matched), targetDir, matched)
				}
				if roots := writeRT.SessionWriteRoots(chatID); len(roots) == 0 {
					t.Fatalf("SandboxPathGrantRuntime did not observe gate write grant for %s", targetDir)
				}
				found, err := ruleGate.RevokeGrant(matched[0].ID)
				testutil.FailErr(t, "RevokeGrant", err)
				if !found {
					t.Fatal("RevokeGrant returned found=false")
				}
				for _, r := range writeRT.SessionWriteRoots(chatID) {
					if r == targetDir {
						t.Fatalf("revoked write grant %s still present in SessionWriteRoots", targetDir)
					}
				}
			})
		}
	})

	t.Run("read_path_broker", func(t *testing.T) {
		protected := pathgrant.Canonical(filepath.Join(t.TempDir(), "protected.key"))
		testutil.FailErr(t, "write protected", os.WriteFile(protected, []byte("secret"), 0o600))
		chatID := "chat-rp"
		chks := &captureApproveCheckpoints{gate: ruleGate, selectRung: hitl.ApprovalRungChat}
		broker := &session.WriteRootCheckpointBroker{
			Checkpoints: chks,
			Runtime:     writeRT,
			ReadRuntime: readRT,
			Authority:   ruleGate,
			Posture:     func(string) gate.Posture { return gate.PostureStrict },
		}
		res, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
			SessionID:        chatID,
			ProjectID:        "proj-i8",
			ProjectDir:       t.TempDir(),
			ToolCallID:       "call-rp",
			Command:          "cat " + protected,
			ProposedReadPath: protected,
			ReadDenyPaths:    []string{protected},
		})
		testutil.FailErr(t, "AuthorizeRead", err)
		if !res.Authorized {
			t.Fatalf("read_path not authorized: %+v", res)
		}
		if len(chks.plans) != 1 {
			t.Fatalf("plans = %d, want 1", len(chks.plans))
		}
		for _, opt := range chks.plans[0].Options {
			if len(opt.Authority) != 1 || opt.Authority[0].Kind != hitl.AuthorityGenericGrant {
				t.Fatalf("read_path option %s authority = %+v, want single generic_grant", opt.ID, opt.Authority)
			}
		}
		var matched []hitl.ApprovalGrant
		for _, g := range ruleGate.ListGrants(chatID) {
			if g.Predicate.Path != nil && g.Predicate.Path.Path == protected {
				matched = append(matched, g)
			}
		}
		if len(matched) != 1 {
			t.Fatalf("ListGrants returned %d grants for %s, want 1", len(matched), protected)
		}
		if reads := readRT.SessionWriteRoots(chatID); len(reads) != 1 || reads[0] != protected {
			t.Fatalf("ReadRuntime did not observe gate read grant: %v", reads)
		}
		_, err = ruleGate.RevokeGrant(matched[0].ID)
		testutil.FailErr(t, "RevokeGrant read", err)
		if reads := readRT.SessionWriteRoots(chatID); len(reads) != 0 {
			t.Fatalf("revoked read grant still present: %v", reads)
		}
	})

	t.Run("native_granted_path_offers", func(t *testing.T) {
		outsideFile := pathgrant.Canonical(filepath.Join(t.TempDir(), "outside.txt"))
		testutil.FailErr(t, "write outside", os.WriteFile(outsideFile, []byte("ok"), 0o600))
		chatID := "chat-gp"
		action := hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "write", Files: []string{outsideFile}},
			Scope:      hitl.ActionScope{ProjectID: "proj-i8", ProjectDir: t.TempDir(), SessionID: chatID},
		}
		offers := settings.GrantedPathOffers(action, gate.FileTarget{Path: outsideFile, Mode: gate.ModeWrite, OutsideRoots: true}, &gate.Decision{Primary: api.GateOutsideRootsWrite}, nil)
		if len(offers) == 0 {
			t.Fatal("expected native path offers")
		}
		for _, offer := range offers {
			if len(offer.Authority) != 1 || offer.Authority[0].Kind != hitl.AuthorityGenericGrant {
				t.Fatalf("native offer %s authority = %+v, want single generic_grant", offer.ID, offer.Authority)
			}
		}
		var chatOffer hitl.ApprovalGrantOffer
		for _, o := range offers {
			if o.Rung == hitl.ApprovalRungChat {
				chatOffer = o
				break
			}
		}
		_, err := ruleGate.ApplyGrant(*chatOffer.Authority[0].Grant)
		testutil.FailErr(t, "install native path grant", err)
		if _, ok := grantedRT.Covers(chatID, "proj-i8", outsideFile, grantedpath.ModeWrite); !ok {
			t.Fatal("grantedpath.Runtime did not observe gate path grant")
		}
		var matched []hitl.ApprovalGrant
		for _, g := range ruleGate.ListGrants(chatID) {
			if g.Predicate.Path != nil && g.Predicate.Path.Path == outsideFile {
				matched = append(matched, g)
			}
		}
		if len(matched) != 1 {
			t.Fatalf("ListGrants returned %d grants for %s, want 1", len(matched), outsideFile)
		}
		_, err = ruleGate.RevokeGrant(matched[0].ID)
		testutil.FailErr(t, "RevokeGrant native", err)
		if _, ok := grantedRT.Covers(chatID, "proj-i8", outsideFile, grantedpath.ModeWrite); ok {
			t.Fatal("revoked native grant still covered by grantedpath.Runtime")
		}
	})
}
