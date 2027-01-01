//go:build darwin || linux

package session

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/osrefusal"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWriteRootApprovalDisclosesNewDirectoryBeforeAnyMutation(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve parent", err)
	root := filepath.Join(parent, "new")
	checkpoints := &cannedWriteRootCheckpoints{}
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: checkpoints, Runtime: runtime,
		ApprovalsDisabled: func(string) bool { return true },
		Posture:           func(string) gate.Posture { return gate.PostureLight },
	}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "chat", ProjectDir: t.TempDir(), ToolCallID: "call", ToolName: "command",
		ProposedWriteRoot: root, CreateDirectory: true,
	})
	testutil.FailErr(t, "decline directory creation", err)
	if !got.Raised || !got.Denied || got.Authorized || checkpoints.requested == nil {
		t.Fatalf("review outcome = %+v", got)
	}
	plan := checkpoints.requested.ApprovalPlan
	if len(plan.PathSubjects) != 1 || !plan.PathSubjects[0].Folder ||
		len(plan.PathSubjects[0].Create) != 1 || plan.PathSubjects[0].Create[0] != root {
		t.Fatalf("approval concealed the creation: %+v", plan.PathSubjects)
	}
	for _, option := range plan.Options {
		if option.Kind == hitl.ApprovalOptionCurrentAction {
			continue
		}
		for _, authority := range option.Authority {
			if len(authority.CreateDirectories) != 1 || authority.CreateDirectories[0].Path != root {
				t.Fatalf("approval bound a different directory: %+v", authority)
			}
		}
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("declined directory was created: %v", err)
	}
	if got := runtime.SessionWriteRoots("chat", ""); len(got) != 0 {
		t.Fatalf("declined directory received authority: %v", got)
	}
}

// TestI6MkdirThenRedirectRaisesNoSecondCard verifies invariant I6 on the
// harness sequence: `mkdir -p F && echo x > F/f`. Approving F at its first rung
// or at the rung above F for this chat covers the redirect to F/f without
// raising a second card.
func TestI6MkdirThenRedirectRaisesNoSecondCard(t *testing.T) {
	for _, rungIndex := range []int{0, 1} {
		name := "first_rung"
		if rungIndex == 1 {
			name = "parent_rung"
		}
		t.Run(name, func(t *testing.T) {
			parent := pathgrant.Canonical(t.TempDir())
			folderF := filepath.Join(parent, "F")
			fileF := filepath.Join(folderF, "f")

			mkdirSubject, err := pathgrant.FileToolSubject("mkdir", folderF, pathgrant.AccessWrite, nil)
			testutil.FailErr(t, "mkdir subject", err)
			if len(mkdirSubject.Rungs) < 2 || mkdirSubject.Rungs[0] != folderF || mkdirSubject.Rungs[1] != parent {
				t.Fatalf("unexpected rungs for F: %v", mkdirSubject.Rungs)
			}

			runtime := approvalstate.NewSandboxPathGrantRuntime()
			// Approve the chosen rung for this chat.
			approvedRung := mkdirSubject.Rungs[rungIndex]
			runtime.SetPathGrantsSource(func(session, _ string) []pathgrant.Path {
				if session != "chat" {
					return nil
				}
				return []pathgrant.Path{{Path: approvedRung, Access: pathgrant.AccessWrite, Tree: true}}
			}, pathgrant.AccessWrite)

			redirectSubject, err := pathgrant.OutputRedirectSubject(fileF)
			testutil.FailErr(t, "redirect subject", err)

			checkpoints := &cannedWriteRootCheckpoints{}
			broker := &WriteRootCheckpointBroker{
				Authority:   settings.BypassApprovalGate{},
				Store:       testutil.StandaloneChats{},
				Checkpoints: checkpoints,
				Runtime:     runtime,
				Posture:     func(string) gate.Posture { return gate.PostureStrict },
			}
			got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID:         "chat",
				ProjectDir:        t.TempDir(),
				ToolCallID:        "call-redirect",
				ToolName:          "command",
				ProposedWriteRoot: redirectSubject.Path,
			})
			testutil.FailErr(t, "authorize redirect after mkdir approval", err)
			if got.Raised || !got.Authorized || checkpoints.requested != nil {
				t.Fatalf("redirect raised a second card or was not authorized: result=%+v requested=%v", got, checkpoints.requested != nil)
			}
		})
	}
}

// TestBroadFolderContainingControlPlaneNoLongerMarkedSensitive verifies D4:
// a folder containing the control-plane config directory is no longer marked
// "broad" or sensitive on the write-root card.
func TestBroadFolderContainingControlPlaneNoLongerMarkedSensitive(t *testing.T) {
	home := pathgrant.Canonical(t.TempDir())
	t.Setenv("HOME", home)
	state := filepath.Join(home, ".config", "paintedwolf-test")
	t.Setenv("LYCAON_CONFIG_DIR", state)
	testutil.FailErr(t, "mkdir state", os.MkdirAll(state, 0o700))

	checkpoints := &cannedWriteRootCheckpoints{}
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: checkpoints,
		Runtime:     runtime,
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID:         "chat",
		ProjectDir:        t.TempDir(),
		ToolCallID:        "call-home",
		ToolName:          "command",
		ProposedWriteRoot: home,
	})
	testutil.FailErr(t, "authorize home write root", err)
	if !got.Raised || checkpoints.requested == nil {
		t.Fatalf("expected card for home under strict posture, got %+v", got)
	}
	details := checkpoints.requested.ApprovalPlan.Subject.Targets[0].Details
	if _, hasBroadDetail := details["control_plane_within"]; hasBroadDetail {
		t.Fatalf("broad detail control_plane_within should be removed (D4), got %+v", details)
	}
}

// TestWriteRootAndReadPathBrokerRefusePathTooLongBeforeCard verifies D23 for
// declared write_root and read_path requests through WriteRootCheckpointBroker.
func TestWriteRootAndReadPathBrokerRefusePathTooLongBeforeCard(t *testing.T) {
	base := pathgrant.Canonical(t.TempDir())
	longPath := base
	for len(longPath) <= pathgrant.MaxCanonicalPathBytes {
		longPath = filepath.Join(longPath, strings.Repeat("a", 100))
	}

	checkpoints := &cannedWriteRootCheckpoints{}
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: checkpoints,
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}

	wRes, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "chat", ProjectDir: t.TempDir(), ToolCallID: "call-w", ToolName: "command",
		ProposedWriteRoot: longPath,
	})
	testutil.FailErr(t, "Authorize overlong write_root", err)
	if !wRes.Denied || wRes.Authorized || wRes.Raised || wRes.DenialCause != isolation.PathDenialPathTooLong {
		t.Fatalf("overlong write_root = %+v, want Denied with PathDenialPathTooLong", wRes)
	}

	rRes, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "chat", ProjectDir: t.TempDir(), ToolCallID: "call-r", ToolName: "command",
		ProposedReadPath: longPath,
	})
	testutil.FailErr(t, "AuthorizeRead overlong read_path", err)
	if !rRes.Denied || rRes.Authorized || rRes.Raised || rRes.DenialCause != isolation.PathDenialPathTooLong {
		t.Fatalf("overlong read_path = %+v, want Denied with PathDenialPathTooLong", rRes)
	}
	if checkpoints.requested != nil {
		t.Fatal("overlong path minted a checkpoint")
	}
}

// TestRedirectSubjectCarriesNestedCreationsThroughBroker verifies D7 wiring on
// the redirect -> broker route: `> A/B/f` with A missing binds A, A/B, and f
// (File: true) onto the card's approval authority, and a declined card leaves
// nothing on disk.
func TestRedirectSubjectCarriesNestedCreationsThroughBroker(t *testing.T) {
	base := pathgrant.Canonical(t.TempDir())
	dirA := filepath.Join(base, "A")
	dirB := filepath.Join(dirA, "B")
	fileF := filepath.Join(dirB, "f")

	subject, err := pathgrant.OutputRedirectSubject(fileF)
	testutil.FailErr(t, "OutputRedirectSubject", err)

	checkpoints := &cannedWriteRootCheckpoints{approve: false}
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: checkpoints,
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "chat", ProjectDir: t.TempDir(), ToolCallID: "call-redir", ToolName: "command",
		ProposedWriteRoot: subject.Path, Subject: &subject,
	})
	testutil.FailErr(t, "Authorize redirect", err)
	if !got.Raised || !got.Denied || got.Authorized || checkpoints.requested == nil {
		t.Fatalf("declined redirect = %+v", got)
	}
	plan := checkpoints.requested.ApprovalPlan
	rec, ok := plan.Option(plan.RecommendedOptionID)
	if !ok || len(rec.Authority) != 1 || rec.Authority[0].Kind != hitl.AuthorityGrant {
		t.Fatalf("missing generic_grant option on redirect plan: %+v", plan)
	}
	creations := rec.Authority[0].CreateDirectories
	if len(creations) != 3 || creations[0].Path != dirA || creations[0].File ||
		creations[1].Path != dirB || creations[1].File ||
		creations[2].Path != fileF || !creations[2].File {
		t.Fatalf("redirect creations = %+v, want [A, A/B, A/B/f(file)]", creations)
	}
	if _, err := os.Lstat(dirA); !os.IsNotExist(err) {
		t.Fatalf("declined redirect created %s: %v", dirA, err)
	}
}

func TestCreationRequiresAUsableParentBeforeAsking(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "make approval store", err)
	authority := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	root := t.TempDir()
	for _, tool := range []string{"write", "mkdir"} {
		t.Run(tool, func(t *testing.T) {
			parent := brokerOutsideDirectory(t)
			t.Cleanup(func() { testutil.FailErr(t, "restore parent access", os.Chmod(parent, 0o755)) })
			child := filepath.Join(parent, "sub", "entry")
			action := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{Tool: tool, Files: []string{child}},
				Scope:      hitl.ActionScope{SessionID: "sess", ProjectID: "project", ProjectDir: root},
			}
			target := &gate.FileTarget{Path: child, Mode: gate.ModeWrite, OutsideRoots: true}
			decision := &gate.Decision{Primary: api.GateOutsideRootsWrite, File: target, Posture: gate.PostureBalanced}
			req := hitl.CheckpointRequest{ProposedAction: &action, Decision: decision}
			result := &hitl.ApprovalResult{Decision: decision}
			ask := command.SandboxWriteRootAsk{
				SessionID: "sess", ProposedWriteRoot: child, ToolName: "command", CreateDirectory: tool == "mkdir",
			}
			checkpoints := &cannedWriteRootCheckpoints{}
			broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: checkpoints, Runtime: approvalstate.NewSandboxPathGrantRuntime()}
			testutil.FailErr(t, "make parent write-only and traversable", os.Chmod(parent, 0o311))
			req.GrantOffers, err = authority.GrantOffers(action, result)
			testutil.FailErr(t, "build write offers", err)
			plan, err := hitl.CompileCheckpointApprovalPlan(req)
			testutil.FailErr(t, "compile write offers", err)
			if len(req.GrantOffers) == 0 || len(plan.Options) == 0 {
				t.Fatalf("usable parent lost its offers: %+v", plan)
			}
			for _, offer := range req.GrantOffers {
				entries := offer.Authority[0].CreateDirectories
				if len(entries) != 2 || entries[0].ParentIdentity == "" || entries[0].File || entries[1].Path != child || entries[1].File != (tool == "write") {
					t.Fatalf("incomplete creation authority for %s: %+v", offer.ID, entries)
				}
			}
			for _, option := range plan.Options {
				if option.Kind != hitl.ApprovalOptionLease {
					continue
				}
				if len(option.Authority[0].CreateDirectories) != 0 {
					t.Fatalf("host write plan %s unexpectedly recorded creations: %+v", option.ID, option.Authority[0].CreateDirectories)
				}
			}
			if os.Geteuid() == 0 {
				return
			}
			testutil.FailErr(t, "remove write permission", os.Chmod(parent, 0o555))
			offers, offerErr := authority.GrantOffers(action, result)
			recompiled, compileErr := hitl.CompileCheckpointApprovalPlan(req)
			answer, brokerErr := broker.Authorize(t.Context(), ask)
			if offers != nil || recompiled != nil {
				t.Fatalf("unusable approval: offers=%v plan=%v", offers, recompiled)
			}
			causes := map[string]error{"offers": offerErr, "compiler": compileErr}
			if ask.CreateDirectory {
				if answer.Authorized || answer.Raised || checkpoints.requested != nil {
					t.Fatalf("unusable mkdir approval: answer=%+v checkpoint=%+v", answer, checkpoints.requested)
				}
				causes["broker"] = brokerErr
			} else {
				testutil.FailErr(t, "non-creating broker ask under unwritable parent", brokerErr)
				if !answer.Raised || answer.Authorized || checkpoints.requested == nil {
					t.Fatalf("non-creating broker ask did not raise a card: answer=%+v checkpoint=%+v", answer, checkpoints.requested)
				}
			}
			for where, cause := range causes {
				reject := toolrejection.AsToolReject(cause)
				if !errors.Is(cause, osrefusal.ErrRefused) || reject == nil || reject.Code != policycode.SystemPathUnavailable ||
					reject.Data["creation_required"] != true || reject.Data["path"] != parent || reject.Data["system_refusal_kind"] != string(osrefusal.KindFilePermissions) {
					t.Fatalf("%s lost the reason for withholding approval: %v, %+v", where, cause, reject)
				}
			}
		})
	}
}
