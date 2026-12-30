//go:build darwin || linux

package session

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/osrefusal"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCreationRequiresAUsableParentBeforeAsking(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "make approval store", err)
	authority := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	root := t.TempDir()
	for _, tool := range []string{"write", "mkdir"} {
		t.Run(tool, func(t *testing.T) {
			parent := pathgrant.Canonical(t.TempDir())
			t.Cleanup(func() { testutil.FailErr(t, "restore parent access", os.Chmod(parent, 0o755)) })
			child := filepath.Join(parent, "sub", "entry")
			action := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{Tool: tool, Files: []string{child}},
				Scope:      hitl.ActionScope{SessionID: "sess", ProjectID: "project", ProjectDir: root},
			}
			target := &gate.FileTarget{Path: child, Mode: gate.ModeWrite, OutsideRoots: true}
			_, decision := gate.Evaluate(gate.Facts{Stage: gate.StagePreSpawn, Ran: gate.ProducerFilePath, File: target}, gate.PostureBalanced)
			req := hitl.CheckpointRequest{ProposedAction: &action, Decision: decision}
			result := &hitl.ApprovalResult{Decision: decision}
			ask := command.SandboxWriteRootAsk{
				SessionID: "sess", ProposedWriteRoot: child, ToolName: "command", CreateDirectory: tool == "mkdir",
			}
			checkpoints := &cannedWriteRootCheckpoints{}
			broker := &WriteRootCheckpointBroker{Checkpoints: checkpoints, Runtime: approvalstate.NewSandboxPathGrantRuntime()}
			testutil.FailErr(t, "make parent write-only and traversable", os.Chmod(parent, 0o311))
			req.GrantOffers, err = authority.GrantOffers(action, result)
			testutil.FailErr(t, "build write offers", err)
			plan, err := hitl.CompileCheckpointApprovalPlan(req)
			testutil.FailErr(t, "compile write offers", err)
			if len(req.GrantOffers) == 0 || len(plan.Options) == 0 {
				t.Fatalf("usable parent lost its offers: %+v", plan)
			}
			for _, option := range plan.Options {
				if option.Kind != hitl.ApprovalOptionLease {
					continue
				}
				entries := option.Authority[0].CreateDirectories
				if len(entries) != 2 || entries[0].ParentIdentity == "" || entries[0].File || entries[1].Path != child || entries[1].File != (tool == "write") {
					t.Fatalf("incomplete creation authority for %s: %+v", option.ID, entries)
				}
			}
			if os.Geteuid() == 0 {
				return
			}
			testutil.FailErr(t, "remove write permission", os.Chmod(parent, 0o555))
			offers, offerErr := authority.GrantOffers(action, result)
			recompiled, compileErr := hitl.CompileCheckpointApprovalPlan(req)
			answer, brokerErr := broker.Authorize(t.Context(), ask)
			if offers != nil || recompiled != nil || answer.Authorized || answer.Raised || checkpoints.requested != nil {
				t.Fatalf("unusable approval: offers=%v plan=%v answer=%+v checkpoint=%+v", offers, recompiled, answer, checkpoints.requested)
			}
			for where, cause := range map[string]error{"offers": offerErr, "compiler": compileErr, "broker": brokerErr} {
				reject := toolrejection.AsToolReject(cause)
				if !errors.Is(cause, osrefusal.ErrRefused) || reject == nil || reject.Code != policycode.ApprovalCreationUnavailable ||
					reject.Data["path"] != parent || reject.Data["system_refusal_kind"] != string(osrefusal.KindFilePermissions) {
					t.Fatalf("%s lost the reason for withholding approval: %v, %+v", where, cause, reject)
				}
			}
		})
	}
}

func TestSystemRefusalSurvivesCommandFeedbackDelivery(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	for _, errno := range []syscall.Errno{syscall.EACCES, syscall.EROFS, syscall.EPERM, syscall.ENOENT} {
		stage, call := &tools.ToolInvocationOut{}, &tools.ToolInvocationOut{}
		path := "dir/file"
		msg, ok := projectpaths.UtilityFailure(stage, path, errno)
		if !ok {
			t.Fatalf("ordinary error was not a command diagnostic: %v", errno)
		}
		call.MergeChild(t.Context(), stage, tools.MergeStageFailed)
		delivered, facts := mgr.ToolPolicy.AfterTool(t.Context(), &api.Session{ID: t.Name()}, "command", nil, msg, 1, call.Facts)
		if !strings.Contains(delivered, msg) || facts.HasCode(policycode.SystemPathRefused) != (errno != syscall.ENOENT) {
			t.Fatalf("%v delivered %q with %+v", errno, delivered, facts)
		}
		if ref := call.Facts.SystemRefusal; ref != nil {
			details := facts.FeedbackFor(policycode.SystemPathRefused).Details
			if details["path"] != path || details["system_refusal_kind"] != string(ref.Kind) {
				t.Fatalf("%v feedback lost path or classification: %+v", errno, details)
			}
		}
	}
}
