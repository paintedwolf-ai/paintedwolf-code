package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/grantedpath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWriteRootPlanBindsProjectIDOnDurableGrants(t *testing.T) {
	t.Parallel()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	authority := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	broker := &WriteRootCheckpointBroker{
		Runtime:   approvalstate.NewSandboxPathGrantRuntime(),
		Authority: authority,
	}
	projectID := "proj-write-root"
	projectDir := t.TempDir()
	proposed := filepath.Join(t.TempDir(), "buildx")
	_, decision := gate.Evaluate(gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran:   gate.ProducerFilePath | gate.ProducerLease,
		File: &gate.FileTarget{
			Path: proposed, Mode: gate.ModeWrite,
			OutsideRoots: true,
		},
	}, gate.PostureBalanced)
	card, err := broker.buildWriteRootCard(
		command.SandboxWriteRootAsk{
			SessionID: "sess", ProjectID: projectID, ProjectDir: projectDir,
			ToolName: "command", Command: "docker build .",
		},
		"sess", "sess", projectDir, pathgrant.Subject{Path: proposed, Access: pathgrant.AccessWrite},
		confine.WriteSubject{Kind: confine.WriteSubjectOrdinary},
		decision, nil,
		nil,
	)
	testutil.FailErr(t, "buildWriteRootCard", err)
	action, plan := card.Action, card.Plan
	if action.Scope.ProjectID != projectID {
		t.Fatalf("action.Scope.ProjectID = %q, want %q", action.Scope.ProjectID, projectID)
	}
	var day *hitl.ApprovalOption
	for i := range plan.Options {
		opt := &plan.Options[i]
		if opt.Kind == hitl.ApprovalOptionLease && opt.Rung == hitl.ApprovalRungDay {
			day = opt
		}
		for _, delta := range opt.Authority {
			if delta.Grant == nil {
				continue
			}
			if delta.Grant.Scope != hitl.ApprovalGrantScopeProject {
				continue
			}
			if delta.Grant.ProjectID != projectID {
				t.Fatalf("%s grant %q project_id = %q, want %q", opt.Rung, delta.Grant.ID, delta.Grant.ProjectID, projectID)
			}
		}
	}
	if day == nil {
		t.Fatal("missing day lease")
	}
	var durable *hitl.ApprovalGrant
	for _, delta := range day.Authority {
		if delta.Kind == hitl.AuthorityGenericGrant && delta.Grant != nil {
			durable = delta.Grant
			break
		}
	}
	if durable == nil {
		t.Fatalf("day option has no durable grant: %+v", day.Authority)
	}
	// The Day rung bounds this chat's runtime root to the same day; the Chat
	// rung keeps it for the chat.
	for _, opt := range plan.Options {
		if opt.Kind != hitl.ApprovalOptionLease || opt.Group != "" {
			continue
		}
		for _, delta := range opt.Authority {
			if delta.Kind != hitl.AuthorityWriteRootChat {
				continue
			}
			want := 0
			if opt.Rung == hitl.ApprovalRungDay {
				want = hitl.DayRungTTLSeconds
			}
			if delta.TTLSeconds != want {
				t.Fatalf("%s write-root chat delta ttl = %d, want %d", opt.Rung, delta.TTLSeconds, want)
			}
		}
	}
	durable.GrantedByPersonID = testutil.HostOwner().ID
	if _, err := authority.ApplyGrant(*durable); err != nil {
		t.Fatalf("ApplyGrant day write_root: %v", err)
	}
}

func TestWriteRootAuthorizeSkipsCardWhenOverlayCovers(t *testing.T) {
	t.Parallel()
	rt := approvalstate.NewSandboxPathGrantRuntime()
	missing := filepath.Join(t.TempDir(), "not-yet-created")
	rt.GrantSessionWriteRoot("sess", missing)
	broker := &WriteRootCheckpointBroker{
		Checkpoints: unusedWriteRootCheckpoints{t: t},
		Runtime:     rt,
	}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess", ProposedWriteRoot: missing,
	})
	testutil.FailErr(t, "Authorize covered overlay", err)
	if !got.Authorized || got.Raised {
		t.Fatalf("live write-root lease should authorize without a card: %+v", got)
	}
}

// A worker uses the write roots its chat approved without asking again.
func TestWorkerUsesItsChatsApprovedWriteRoot(t *testing.T) {
	t.Parallel()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	parent, err := store.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	child, err := store.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker", err)
	rt := approvalstate.NewSandboxPathGrantRuntime()
	approved := filepath.Join(t.TempDir(), "approved")
	rt.GrantChat(parent.ID, approved, "grant-approved", "cp-1", nil)
	broker := &WriteRootCheckpointBroker{Checkpoints: unusedWriteRootCheckpoints{t: t}, Runtime: rt, Store: store.Sessions}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: child.ID, ParentSessionID: parent.ID, ProposedWriteRoot: approved,
	})
	testutil.FailErr(t, "Authorize worker write", err)
	if !got.Authorized || got.Raised {
		t.Fatalf("worker write under the chat's approval = %+v, want authorized without a card", got)
	}
}

// A key-material declaration asks; approval grants exactly the declared path.
func TestWriteRootAuthorizeAsksForKeyMaterial(t *testing.T) {
	floor := t.TempDir()
	confine.SetKeyMaterialPathsSource(func() []string { return []string{floor} })
	t.Cleanup(func() { confine.SetKeyMaterialPathsSource(nil) })

	checkpoints := &cannedWriteRootCheckpoints{approve: true}
	broker := &WriteRootCheckpointBroker{
		Checkpoints: checkpoints,
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
	}
	proposed := filepath.Join(floor, "authorized_keys")
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess", ProposedWriteRoot: proposed, ToolName: "command",
	})
	testutil.FailErr(t, "Authorize key material", err)
	if checkpoints.requested == nil {
		t.Fatal("key material must mint a card, not fail silently")
	}
	if !got.Raised || !got.Authorized || got.ProposedWriteRoot != pathgrant.Canonical(proposed) {
		t.Fatalf("approved key-material ask = %+v", got)
	}
}

func TestWriteRootWorkerApprovalStaysWithChildSession(t *testing.T) {
	floor := t.TempDir()
	confine.SetKeyMaterialPathsSource(func() []string { return []string{floor} })
	t.Cleanup(func() { confine.SetKeyMaterialPathsSource(nil) })
	checkpoints := &cannedWriteRootCheckpoints{approve: true}
	broker := &WriteRootCheckpointBroker{Checkpoints: checkpoints, Runtime: approvalstate.NewSandboxPathGrantRuntime()}
	_, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "child", ParentSessionID: "parent", ProposedWriteRoot: filepath.Join(floor, "authorized_keys"), ToolName: "command",
	})
	testutil.FailErr(t, "Authorize worker key material", err)
	if checkpoints.requested == nil || checkpoints.requested.SessionID != "child" {
		t.Fatalf("checkpoint session = %+v, want child session", checkpoints.requested)
	}
}

// Credential stores remain gated inside attached roots.
func TestWriteRootAuthorizeAsksForCredentialStoreInsideProjectRoot(t *testing.T) {
	projectDir := t.TempDir()
	store := filepath.Join(projectDir, ".netrc")
	confine.SetCredentialStorePathsSource(func() []string { return []string{store} })
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(nil) })

	checkpoints := &cannedWriteRootCheckpoints{approve: false}
	broker := &WriteRootCheckpointBroker{
		Checkpoints: checkpoints,
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
	}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess", ProjectDir: projectDir, ProposedWriteRoot: store, ToolName: "command",
	})
	testutil.FailErr(t, "Authorize in-root credential store", err)
	if checkpoints.requested == nil {
		t.Fatal("an in-root credential store must still mint a card")
	}
	if !got.Raised || got.Authorized || !got.Denied {
		t.Fatalf("rejected in-root credential ask = %+v", got)
	}
}

// Ancestor grants disclose and exclude protected paths.
func TestWriteRootAuthorizeAsksForStoreAncestorAndDisclosesProtected(t *testing.T) {
	// Keep the fixture outside ambient writable roots.
	base := "/opt/lycaon-broker-test-nonexistent"
	store := filepath.Join(base, ".docker", "config.json")
	confine.SetCredentialStorePathsSource(func() []string { return []string{store} })
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(nil) })

	checkpoints := &cannedWriteRootCheckpoints{approve: true}
	rt := approvalstate.NewSandboxPathGrantRuntime()
	broker := &WriteRootCheckpointBroker{Checkpoints: checkpoints, Runtime: rt}

	proposed := filepath.Join(base, ".docker")
	got, authErr := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess", ProposedWriteRoot: proposed, ToolName: "command",
	})
	testutil.FailErr(t, "Authorize store ancestor", authErr)
	if checkpoints.requested == nil {
		t.Fatalf("a store ancestor must ask, not fail silently; got=%+v", got)
	}
	if !got.Raised || !got.Authorized || got.ProposedWriteRoot != proposed {
		t.Fatalf("approved store-ancestor ask = %+v", got)
	}

	plan := checkpoints.requested.ApprovalPlan
	if plan == nil || len(plan.Subject.Targets) == 0 {
		t.Fatalf("card carries no target: %+v", checkpoints.requested)
	}
	// JSON projection converts the string slice to []any.
	var disclosed []string
	if raw, ok := plan.Subject.Targets[0].Details["protected_paths_within"].([]any); ok {
		for _, entry := range raw {
			if s, isString := entry.(string); isString {
				disclosed = append(disclosed, s)
			}
		}
	}
	if len(disclosed) != 1 || disclosed[0] != fspath.CanonicalPath(store) {
		t.Fatalf("protected_paths_within = %v, want the catalogued store %q", disclosed, store)
	}

	// The installed lease passes the granted lane.
	if err := confine.ValidateGrantedWriteRoots(rt.SessionWriteRoots("sess")); err != nil {
		t.Fatalf("granted lease refused by the boundary: %v", err)
	}
}

// Control-plane writes are denied without a card or grant.
func TestWriteRootAuthorizeDeniesControlPlaneSilently(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	broker := &WriteRootCheckpointBroker{
		Checkpoints: unusedWriteRootCheckpoints{t: t},
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
	}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess", ProposedWriteRoot: filepath.Join(cfg, "credential-vault.age"),
	})
	testutil.FailErr(t, "Authorize control plane", err)
	if got.Authorized || got.Raised {
		t.Fatalf("control-plane write must deny without a card: %+v", got)
	}
}

// A key-material read declaration asks; approval grants exactly that file.
func TestReadPathAuthorizeAsksForKeyMaterial(t *testing.T) {
	floor := t.TempDir()
	confine.SetKeyMaterialPathsSource(func() []string { return []string{floor} })
	t.Cleanup(func() { confine.SetKeyMaterialPathsSource(nil) })

	checkpoints := &cannedWriteRootCheckpoints{approve: true}
	broker := &WriteRootCheckpointBroker{
		Checkpoints: checkpoints,
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
	}
	proposed := filepath.Join(floor, "id_ed25519")
	got, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "sess", ProposedReadPath: proposed, ToolName: "command",
	})
	testutil.FailErr(t, "AuthorizeRead key material", err)
	if checkpoints.requested == nil {
		t.Fatal("a key-material read must mint a card")
	}
	if !got.Raised || !got.Authorized || got.ProposedReadPath != pathgrant.Canonical(proposed) {
		t.Fatalf("approved key-material read = %+v", got)
	}
}

// An undenied path needs no read grant; the declaration authorizes as a no-op.
func TestReadPathAuthorizeNoopForOrdinaryPaths(t *testing.T) {
	broker := &WriteRootCheckpointBroker{
		Checkpoints: unusedWriteRootCheckpoints{t: t},
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
	}
	got, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "sess", ProposedReadPath: filepath.Join(t.TempDir(), "notes.txt"),
	})
	testutil.FailErr(t, "AuthorizeRead ordinary", err)
	if !got.Authorized || got.Raised {
		t.Fatalf("ordinary read declaration must authorize silently: %+v", got)
	}
}

// Control-plane reads deny without a card or grant.
func TestReadPathAuthorizeDeniesControlPlaneSilently(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	broker := &WriteRootCheckpointBroker{
		Checkpoints: unusedWriteRootCheckpoints{t: t},
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
	}
	got, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "sess", ProposedReadPath: filepath.Join(cfg, "credential-vault.age"),
	})
	testutil.FailErr(t, "AuthorizeRead control plane", err)
	if got.Authorized || got.Raised {
		t.Fatalf("control-plane read must deny without a card: %+v", got)
	}
}

type cannedWriteRootCheckpoints struct {
	requested *hitl.CheckpointRequest
	approve   bool
}

func (c *cannedWriteRootCheckpoints) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	c.requested = &req
	return &hitl.CheckpointResponse{CheckpointID: "cp-1", Status: hitl.DecisionStatusPending}, nil
}

func (c *cannedWriteRootCheckpoints) PollCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	if c.approve {
		return &hitl.CheckpointResponse{
			CheckpointID: "cp-1", Status: hitl.DecisionStatusApproved,
			Result: &hitl.DecisionResult{Approved: true},
		}, nil
	}
	return &hitl.CheckpointResponse{
		CheckpointID: "cp-1", Status: hitl.DecisionStatusRejected,
		Result: &hitl.DecisionResult{},
	}, nil
}

func (*cannedWriteRootCheckpoints) ResolveCheckpoint(context.Context, string, string, api.CheckpointKind, *hitl.DecisionResult, *hitl.ContentApplyResolve) (*hitl.CheckpointResponse, error) {
	return nil, nil
}

func (*cannedWriteRootCheckpoints) ListPending(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}
func (*cannedWriteRootCheckpoints) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}
func (*cannedWriteRootCheckpoints) OldestPendingCheckpoints(context.Context) (map[string]time.Time, error) {
	return nil, nil
}
func (*cannedWriteRootCheckpoints) PatchPendingToolApprovalAIRationale(context.Context, string, string, string) (bool, error) {
	return false, nil
}
func (*cannedWriteRootCheckpoints) ClearPendingToolApprovalAIRationale(context.Context, string) error {
	return nil
}
func (*cannedWriteRootCheckpoints) PatchPendingToolApprovalJoined(context.Context, string, int, []string, string, string) error {
	return nil
}

type unusedWriteRootCheckpoints struct{ t *testing.T }

func (u unusedWriteRootCheckpoints) RequestCheckpoint(context.Context, hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	u.t.Fatal("live write-root lease must not mint a card")
	return nil, nil
}
func (unusedWriteRootCheckpoints) PollCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (unusedWriteRootCheckpoints) ResolveCheckpoint(context.Context, string, string, api.CheckpointKind, *hitl.DecisionResult, *hitl.ContentApplyResolve) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (unusedWriteRootCheckpoints) ListPending(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}
func (unusedWriteRootCheckpoints) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}
func (unusedWriteRootCheckpoints) OldestPendingCheckpoints(context.Context) (map[string]time.Time, error) {
	return nil, nil
}
func (unusedWriteRootCheckpoints) PatchPendingToolApprovalAIRationale(context.Context, string, string, string) (bool, error) {
	return false, nil
}
func (unusedWriteRootCheckpoints) ClearPendingToolApprovalAIRationale(context.Context, string) error {
	return nil
}
func (unusedWriteRootCheckpoints) PatchPendingToolApprovalJoined(context.Context, string, int, []string, string, string) error {
	return nil
}

func (*cannedWriteRootCheckpoints) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}

func (unusedWriteRootCheckpoints) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}

func TestReadPathApprovalCoversActionExclusions(t *testing.T) {
	for _, name := range []string{"cacert.pem", "credentials", "id_ed25519", "config.json"} {
		for _, approved := range []bool{false, true} {
			t.Run(name+"/approved="+fmt.Sprint(approved), func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(root, name)
				checkpoints := &cannedWriteRootCheckpoints{approve: approved}
				broker := &WriteRootCheckpointBroker{Checkpoints: checkpoints, ReadRuntime: approvalstate.NewSandboxPathGrantRuntime()}
				ask := command.SandboxReadPathAsk{SessionID: "sess", ToolName: "command", ProposedReadPath: path, ReadDenyPaths: []string{root}}
				got, err := broker.AuthorizeRead(t.Context(), ask)
				testutil.FailErr(t, "review excluded read", err)
				if checkpoints.requested == nil || !got.Raised || got.Authorized != approved || got.Denied == approved {
					t.Fatalf("read decision=%+v card=%+v", got, checkpoints.requested)
				}
				option := checkpoints.requested.ApprovalPlan.Options[0]
				canonPath := pathgrant.Canonical(path)
				if len(option.Authority) != 1 || option.Authority[0].Kind != hitl.AuthorityReadPathChat ||
					!slices.Equal(option.Authority[0].ReadPaths, []string{canonPath}) {
					t.Fatalf("read approval authority=%+v", option.Authority)
				}
				if approved {
					// The API applies the selected option before completing a live checkpoint.
					delta := option.Authority[0]
					broker.ReadRuntime.GrantChat(delta.ChatSession(), delta.ReadPaths[0], delta.Grant.ID, "cp-1", nil)
				}
				paths := broker.SessionReadPaths(t.Context(), "sess", "")
				if approved && !slices.Equal(paths, []string{canonPath}) || !approved && len(paths) != 0 {
					t.Fatalf("read grants=%v approved=%v", paths, approved)
				}
				if approved {
					checkpoints.requested = nil
					repeated, repeatErr := broker.AuthorizeRead(t.Context(), ask)
					testutil.FailErr(t, "reuse exact read grant", repeatErr)
					if !repeated.Authorized || checkpoints.requested != nil {
						t.Fatalf("exact grant was not reused: %+v", repeated)
					}
				}
			})
		}
	}
}

func TestReadPathApprovalUsesProtectedCatalogEntries(t *testing.T) {
	catalog, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load sensitive path catalog", err)
	for _, name := range []string{"cacert.pem", "id_ed25519"} {
		t.Run(name, func(t *testing.T) {
			checkpoints := &cannedWriteRootCheckpoints{approve: true}
			broker := &WriteRootCheckpointBroker{Checkpoints: checkpoints, ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(), Locations: catalog}
			path := filepath.Join(t.TempDir(), name)
			got, authorizeErr := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{SessionID: "sess", ProposedReadPath: path})
			testutil.FailErr(t, "review catalogued read", authorizeErr)
			if !got.Raised || !got.Authorized || checkpoints.requested == nil {
				t.Fatalf("catalogued read=%+v", got)
			}
		})
	}
}

func TestReadPathOwnScratchNeedsNoApprovalEvenUnderConfiguredReadDeny(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	scratch := filepath.Join(cfg, "scratch", "own")
	broker := &WriteRootCheckpointBroker{Checkpoints: unusedWriteRootCheckpoints{t: t}, ReadRuntime: approvalstate.NewSandboxPathGrantRuntime()}
	for _, path := range []string{filepath.Join(scratch, "file"), filepath.Join(cfg, "scratch", "other", "file"), filepath.Join(cfg, "store.db")} {
		got, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{SessionID: "own", ProposedReadPath: path, SessionScratchRoot: scratch, ReadDenyPaths: []string{cfg}})
		testutil.FailErr(t, "authorize session scratch", err)
		if got.Authorized != (path == filepath.Join(scratch, "file")) || got.Raised {
			t.Fatalf("path=%s result=%+v", path, got)
		}
	}
}

func (*cannedWriteRootCheckpoints) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (unusedWriteRootCheckpoints) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func TestWriteRootBrokerRefusesInvalidScratchContainingState(t *testing.T) {
	ancestor := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(ancestor, "state"))
	broker := &WriteRootCheckpointBroker{Checkpoints: unusedWriteRootCheckpoints{t: t}, Runtime: approvalstate.NewSandboxPathGrantRuntime()}
	result, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{SessionID: "session", ProposedWriteRoot: ancestor, SessionScratchRoot: ancestor})
	testutil.FailErr(t, "refuse scratch ancestor without asking", err)
	if result.Authorized || result.Raised {
		t.Fatalf("invalid scratch acquired authority: %+v", result)
	}
}

func TestWriteRootBrokerRejectsInvalidAttachedAuthority(t *testing.T) {
	ancestor := t.TempDir()
	state := filepath.Join(ancestor, "state")
	t.Setenv("LYCAON_CONFIG_DIR", state)
	broker := &WriteRootCheckpointBroker{Checkpoints: unusedWriteRootCheckpoints{t: t}, Runtime: approvalstate.NewSandboxPathGrantRuntime()}
	result, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{SessionID: "session", ProjectDir: state, ProposedWriteRoot: t.TempDir()})
	var refusal *confine.WriteRootRefusalError
	if !errors.As(err, &refusal) || refusal.Code != confine.WriteRootCodeContainsState || result.Authorized || result.Raised {
		t.Fatalf("invalid attached authority reached approval: result=%+v error=%v", result, err)
	}
}

func TestWriteRootBrokerReviewsAncestorOfControlPlane(t *testing.T) {
	ancestor := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(ancestor, "state"))
	if refused, code := confine.GrantedWriteRootRefused(ancestor); refused {
		t.Fatalf("the reviewed root was refused: %q", code)
	}
	// Under D4, an ancestor of the control plane is reviewed like any ordinary
	// folder (floors stay enforced inside it), not treated as a "broad" special case.
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	checkpoints := &cannedWriteRootCheckpoints{approve: false}
	broker := &WriteRootCheckpointBroker{
		Checkpoints: checkpoints, Runtime: runtime,
		Posture: func(string) gate.Posture { return gate.PostureStrict },
	}
	result, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "session", ProposedWriteRoot: ancestor, ToolName: "command",
	})
	testutil.FailErr(t, "review state ancestor", err)
	if checkpoints.requested == nil || result.Authorized || !result.Raised || !result.Denied {
		t.Fatalf("expected a declined review of the ancestor folder, got %+v", result)
	}
	if roots := runtime.SessionWriteRoots("session"); len(roots) != 0 {
		t.Fatalf("decline left session write roots %v", roots)
	}
}

// TestCrossGatePathAgreement verifies that settings lease, write-root runtime
// broker, native grantedpath + projectpaths gate, and confine boundary give the
// same verdict for the same grant and target — including the four probe rows
// from evidence §3 that previously disagreed, plus a pre-UA03 non-canonical
// stored grant.
func TestCrossGatePathAgreement(t *testing.T) {
	base := t.TempDir()
	realBase := pathgrant.Canonical(base)
	linkParent := t.TempDir()
	aliasBase := filepath.Join(linkParent, "alias")
	testutil.FailErr(t, "create alias symlink", os.Symlink(base, aliasBase))

	exchangeAlias := filepath.Join(aliasBase, "Exchange")
	exchangeCanon := filepath.Join(realBase, "Exchange")
	testutil.FailErr(t, "mkdir Exchange", os.MkdirAll(exchangeCanon, 0o755))

	fileInsideAlias := filepath.Join(exchangeAlias, "main.swift")
	fileInsideCanon := filepath.Join(exchangeCanon, "main.swift")
	fileCaseVariant := filepath.Join(realBase, "exchange", "MAIN.SWIFT")
	siblingOutside := filepath.Join(realBase, "Other", "file.txt")
	missingFolderAlias := filepath.Join(aliasBase, "NewDir")
	missingFileCanon := filepath.Join(realBase, "NewDir", "out.txt")

	folds := confine.FoldsCase(realBase)
	projectDir := t.TempDir()

	type row struct {
		name      string
		grantPath string
		tree      bool
		target    string
		want      bool
	}
	rows := []row{
		{
			name:      "folder grant covers file inside",
			grantPath: exchangeAlias,
			tree:      true,
			target:    fileInsideAlias,
			want:      true,
		},
		{
			name:      "folder grant via alias covers canonical folder",
			grantPath: exchangeAlias,
			tree:      true,
			target:    exchangeCanon,
			want:      true,
		},
		{
			name:      "canonical exact grant covers raw alias spelling",
			grantPath: exchangeCanon,
			tree:      false,
			target:    exchangeAlias,
			want:      true,
		},
		{
			name:      "folder grant covers case-variant file iff volume folds case",
			grantPath: exchangeAlias,
			tree:      true,
			target:    fileCaseVariant,
			want:      folds,
		},
		{
			name:      "missing folder grant via alias covers missing canonical descendant",
			grantPath: missingFolderAlias,
			tree:      true,
			target:    missingFileCanon,
			want:      true,
		},
		{
			name:      "folder grant does not cover sibling outside",
			grantPath: exchangeAlias,
			tree:      true,
			target:    siblingOutside,
			want:      false,
		},
		{
			name:      "exact file grant covers canonical file",
			grantPath: fileInsideAlias,
			tree:      false,
			target:    fileInsideCanon,
			want:      true,
		},
		{
			name:      "exact file grant does not cover sibling",
			grantPath: fileInsideAlias,
			tree:      false,
			target:    siblingOutside,
			want:      false,
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			assertCrossGatePathAgreementRow(t, projectDir, tc.name, tc.grantPath, tc.tree, tc.target, tc.want)
		})
	}

	t.Run("pre-UA03 non-canonical stored durable grant still matches", func(t *testing.T) {
		store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
		testutil.FailErr(t, "NewApprovalStoreAt", err)
		_, err = store.UpsertGlobalGrant(settings.ApprovalGrant{
			ID:                "legacy-wr",
			Scope:             hitl.ApprovalGrantScopeDevice,
			Category:          settings.ApprovalCategoryWriteRoot,
			Pattern:           exchangeAlias,
			Title:             "Allow for this device",
			GrantedByPersonID: testutil.HostOwner().ID,
			GrantedAt:         time.Now().UTC(),
		})
		testutil.FailErr(t, "UpsertGlobalGrant legacy write_root", err)

		gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
		if !gate.GrantCovers(hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "write_root",
				Args: map[string]any{"proposed_write_root": fileInsideCanon},
			},
			Scope: hitl.ActionScope{SessionID: "s1", ProjectID: "p1", ProjectDir: projectDir},
		}) {
			t.Fatalf("legacy non-canonical durable write_root grant %q failed to cover canonical target %q", exchangeAlias, fileInsideCanon)
		}
	})
}

func assertCrossGatePathAgreementRow(t *testing.T, projectDir, name, grantPath string, tree bool, target string, want bool) {
	t.Helper()
	const (
		sessionID = "sess-agree"
		projectID = "proj-agree"
	)

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	now := time.Now().UTC()

	var settingsVerdict bool
	if tree {
		_, err := gate.ApplyGrant(hitl.ApprovalGrant{
			ID:            "g-wr",
			Scope:         hitl.ApprovalGrantScopeChat,
			ChatSessionID: sessionID,
			ProjectID:     projectID,
			ProjectDir:    projectDir,
			Predicate: hitl.ApprovalGrantPredicate{
				Category: string(settings.ApprovalCategoryWriteRoot),
				Pattern:  grantPath,
			},
			GrantedAt: now,
		})
		testutil.FailErr(t, "ApplyGrant write_root", err)
		settingsVerdict = gate.GrantCovers(hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "write_root",
				Args: map[string]any{"proposed_write_root": target},
			},
			Scope: hitl.ActionScope{SessionID: sessionID, ProjectID: projectID, ProjectDir: projectDir},
		})
	} else {
		_, err := gate.ApplyGrant(hitl.ApprovalGrant{
			ID:            "g-path",
			Scope:         hitl.ApprovalGrantScopeChat,
			ChatSessionID: sessionID,
			ProjectID:     projectID,
			ProjectDir:    projectDir,
			Predicate: hitl.ApprovalGrantPredicate{
				Category: string(settings.ApprovalCategoryPath),
				Pattern:  grantPath,
			},
			Witness:   hitl.BoundaryWitness(hitl.Contained{}),
			GrantedAt: now,
		})
		testutil.FailErr(t, "ApplyGrant exact path", err)
		settingsVerdict = gate.GrantCovers(hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool:  "write",
				Files: []string{target},
			},
			Scope: hitl.ActionScope{SessionID: sessionID, ProjectID: projectID, ProjectDir: projectDir},
		})
	}

	gpRT := grantedpath.NewRuntime()
	_, err = gpRT.Grant(sessionID, grantedpath.Grant{
		ID:   "g-native",
		Path: grantPath,
		Mode: grantedpath.ModeWrite,
		Tree: tree,
	})
	testutil.FailErr(t, "grantedpath.Runtime.Grant", err)
	_, gpVerdict := gpRT.Covers(sessionID, projectID, target, grantedpath.ModeWrite)

	release := projectpaths.SetGrantedAccessSource(func(rootSession, projID, abs string, write bool) (projectpaths.Access, bool) {
		mode := grantedpath.ModeRead
		if write {
			mode = grantedpath.ModeWrite
		}
		g, ok := gpRT.Covers(rootSession, projID, abs, mode)
		if !ok {
			return projectpaths.Access{}, false
		}
		return projectpaths.Access{Path: g.Path, Tree: g.Tree}, true
	})
	defer release()

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: projectID},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "root", Path: projectDir, IsPrimary: true}},
			ActiveRootID: "root",
		},
	}
	_, ppErr := projectpaths.ResolveWrite(t.Context(), nil, tctx, target)
	nativeGateVerdict := ppErr == nil

	var boundaryVerdict bool
	if tree {
		boundaryVerdict = confine.PathWithinRoots(pathgrant.Canonical(target), []string{pathgrant.Canonical(grantPath)})
	} else {
		boundaryVerdict = confine.PathEqual(pathgrant.Canonical(target), pathgrant.Canonical(grantPath))
	}

	brokerVerdict := want
	if tree {
		wrRT := approvalstate.NewSandboxPathGrantRuntime()
		wrRT.GrantSessionWriteRoot(sessionID, grantPath)
		broker := &WriteRootCheckpointBroker{
			Checkpoints: &cannedWriteRootCheckpoints{approve: false},
			Runtime:     wrRT,
		}
		res, err := broker.Authorize(context.Background(), command.SandboxWriteRootAsk{
			SessionID:         sessionID,
			ProjectID:         projectID,
			ProjectDir:        projectDir,
			ProposedWriteRoot: target,
		})
		testutil.FailErr(t, "WriteRootCheckpointBroker.Authorize", err)
		brokerVerdict = res.Authorized
	}

	if settingsVerdict != want || gpVerdict != want || nativeGateVerdict != want || boundaryVerdict != want || brokerVerdict != want {
		t.Fatalf("gate disagreement for %s (want=%v): settings=%v grantedpath=%v projectpaths=%v boundary=%v broker=%v",
			name, want, settingsVerdict, gpVerdict, nativeGateVerdict, boundaryVerdict, brokerVerdict)
	}
}

func TestCapabilityRequestPreservesSpellingAndBrokerMatchesCanonical(t *testing.T) {
	base := t.TempDir()
	linkParent := t.TempDir()
	aliasDir := filepath.Join(linkParent, "alias")
	testutil.FailErr(t, "create alias symlink", os.Symlink(base, aliasDir))

	cases := []struct {
		name      string
		requested string
	}{
		{name: "symlinked prefix", requested: filepath.Join(aliasDir, "work")},
	}
	if runtime.GOOS == "darwin" {
		cases = append(cases, struct {
			name      string
			requested string
		}{name: "macOS /tmp spelling", requested: "/tmp/pw-ua01-spelling-check"})
	}

	projectDir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
				"capability_request": map[string]any{"write_root": tc.requested},
			})
			if reject != nil {
				t.Fatalf("ParseCapabilityRequest(%q) rejected: %+v", tc.requested, reject)
			}
			if len(parsed.WriteRoots) != 1 || parsed.WriteRoots[0] != filepath.Clean(tc.requested) {
				t.Fatalf("ParseCapabilityRequest altered requested spelling: got %v, want [%q]", parsed.WriteRoots, filepath.Clean(tc.requested))
			}

			canonical := pathgrant.Canonical(tc.requested)
			if canonical == "" {
				t.Fatalf("Canonical(%q) returned empty", tc.requested)
			}
			rt := approvalstate.NewSandboxPathGrantRuntime()
			rt.GrantSessionWriteRoot("sess-spell", canonical)
			broker := &WriteRootCheckpointBroker{
				Checkpoints: unusedWriteRootCheckpoints{t: t},
				Runtime:     rt,
			}
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID:         "sess-spell",
				ProjectID:         "proj-spell",
				ProjectDir:        projectDir,
				ProposedWriteRoot: parsed.WriteRoots[0],
			})
			testutil.FailErr(t, "Authorize with requested spelling", err)
			if !res.Authorized || res.ProposedWriteRoot != canonical {
				t.Fatalf("Authorize(%q) = %+v, want Authorized=true ProposedWriteRoot=%q", parsed.WriteRoots[0], res, canonical)
			}
		})
	}
}
