package sessions_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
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
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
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

func (c *i6Checkpoints) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	c.cardCount++
	if req.ApprovalPlan != nil {
		for _, opt := range req.ApprovalPlan.Options {
			if opt.Disabled || opt.Rung != c.selectRung {
				continue
			}
			for _, delta := range opt.Authority {
				if delta.Kind == hitl.AuthorityGenericGrant && delta.Grant != nil {
					g := *delta.Grant
					if !g.Granted() {
						g.GrantedByPersonID = testutil.HostOwner().ID
					}
					if _, err := c.gate.ApplyGrant(g); err != nil {
						return nil, err
					}
				}
			}
			return &hitl.CheckpointResponse{
				CheckpointID: "chk-i6-" + opt.ID,
				Status:       hitl.DecisionStatusApproved,
				Result:       &hitl.DecisionResult{Approved: true},
			}, nil
		}
	}
	return &hitl.CheckpointResponse{
		CheckpointID: "chk-i6",
		Status:       hitl.DecisionStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (c *i6Checkpoints) PollCheckpoint(_ context.Context, id string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: id,
		Status:       hitl.DecisionStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (c *i6Checkpoints) ApprovalReviewSuppressed(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}

func (c *i6Checkpoints) SessionApprovalDenied(_ context.Context, _ string) (bool, error) {
	return false, nil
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
			if !evalRes.Required() {
				t.Fatalf("expected native write to %s to require approval before grant, got %+v", targetFile, evalRes)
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
			g := chosen.Grant
			if !g.Granted() {
				g.GrantedByPersonID = testutil.HostOwner().ID
			}
			_, err = ruleGate.ApplyGrant(g)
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
			if evalRes.Required() {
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

type ua04Fixture struct {
	home        string
	configDir   string
	projectDir  string
	outsideDir  string
	outsideFile string
	siblingFile string
	nestedFile  string
	symlinkDir  string
	symlinkFile string
	sshDir      string
	sshKey      string
	sshOtherKey string
	awsCreds    string
	controlFile string
}

func newUA04Fixture(t *testing.T) ua04Fixture {
	t.Helper()
	admissiontest.Enable(t)
	base := pathgrant.Canonical(t.TempDir())
	home := filepath.Join(base, "home")
	configDir := filepath.Join(base, "state")
	projectDir := filepath.Join(base, "project")
	outsideDir := filepath.Join(home, "work", "outside")
	nestedDir := filepath.Join(outsideDir, "nested")
	sshDir := filepath.Join(home, ".ssh")
	awsDir := filepath.Join(home, ".aws")

	for _, dir := range []string{home, configDir, projectDir, outsideDir, nestedDir, sshDir, awsDir} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
	}
	t.Setenv("HOME", home)
	t.Setenv(configdir.EnvConfigDir, configDir)

	outsideFile := filepath.Join(outsideDir, "target.txt")
	siblingFile := filepath.Join(outsideDir, "sibling.txt")
	nestedFile := filepath.Join(nestedDir, "deep.txt")
	sshKey := filepath.Join(sshDir, "id_ed25519")
	sshOtherKey := filepath.Join(sshDir, "id_rsa")
	awsCreds := filepath.Join(awsDir, "credentials")
	controlFile := filepath.Join(configDir, "approvals.yaml")

	for _, f := range []string{outsideFile, siblingFile, nestedFile, sshKey, sshOtherKey, awsCreds, controlFile} {
		testutil.FailErr(t, "seed "+f, os.WriteFile(f, []byte("seed"), 0o600))
	}

	symlinkDir := filepath.Join(base, "outside-link")
	testutil.FailErr(t, "symlink outsideDir", os.Symlink(outsideDir, symlinkDir))
	symlinkFile := filepath.Join(symlinkDir, "target.txt")

	prevKey := confine.SetKeyMaterialPathsSource(func() []string { return []string{"~/.ssh"} })
	t.Cleanup(func() { confine.SetKeyMaterialPathsSource(prevKey) })
	prevCred := confine.SetCredentialStorePathsSource(func() []string { return []string{"~/.aws/credentials"} })
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(prevCred) })

	return ua04Fixture{
		home:        home,
		configDir:   configDir,
		projectDir:  projectDir,
		outsideDir:  outsideDir,
		outsideFile: outsideFile,
		siblingFile: siblingFile,
		nestedFile:  nestedFile,
		symlinkDir:  symlinkDir,
		symlinkFile: symlinkFile,
		sshDir:      sshDir,
		sshKey:      sshKey,
		sshOtherKey: sshOtherKey,
		awsCreds:    awsCreds,
		controlFile: controlFile,
	}
}

func newTestRuleGate(t *testing.T) *settings.RuleApprovalGate {
	t.Helper()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	return settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
}

func installPathGrant(t *testing.T, ruleGate *settings.RuleApprovalGate, sessionID, projectID string, scope hitl.ApprovalGrantScope, p pathgrant.Path) {
	t.Helper()
	canonical := pathgrant.Canonical(p.Path)
	p.Path = canonical
	grant := hitl.ApprovalGrant{
		GrantedByPersonID: testutil.HostOwner().ID,
		ID:                hitl.ApprovalGrantID(scope, hitl.ApprovalGrantCategoryPath, canonical, projectID, sessionID, hitl.ApprovalGrantWitness{}, nil),
		Scope:             scope,
		ChatSessionID:     sessionID,
		ProjectID:         projectID,
		Title:             "Allow path access",
		Coverage:          canonical,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath,
			Pattern:  canonical,
			Path:     &p,
		},
	}
	_, err := ruleGate.ApplyGrant(grant)
	testutil.FailErr(t, "ApplyGrant", err)
}

func boundaryAndNativeContext(t *testing.T, ruleGate *settings.RuleApprovalGate, sessionID, projectID, projectDir string) (tools.ToolContext, *confine.Confinement) {
	t.Helper()
	grants := ruleGate.PathGrants(sessionID, projectID)
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: projectID},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "proj", Path: projectDir, IsPrimary: true}},
			ActiveRootID: "proj",
		},
		Files: tools.InvocationFiles{
			PathGrants:       grants,
			PathGrantsSource: ruleGate.PathGrants,
		},
	}
	inputs := tools.ActionConfineInputsForContext(tctx, nil)
	req := hitl.ActionConfineRequest(inputs)
	tctx.Files.GrantedWriteRoots = append([]string(nil), req.GrantedWriteRoots...)
	c, ok := confine.ConfinementFor(req, "ua04_test")
	if !ok || c == nil {
		t.Skip("confinement unavailable on this platform")
	}
	return tctx, c
}

// TestUA04_I2_NativeGateAndBoundaryVerdictAgreement verifies Invariant I2:
// for generated grants and targets, the native file gate (projectpaths) and the
// command boundary (confine.BoundaryOf(c).Filesystem.Verdict) give the same
// verdict from the single PathGrants(session, project) input.
func TestUA04_I2_NativeGateAndBoundaryVerdictAgreement(t *testing.T) {
	f := newUA04Fixture(t)

	grantCases := []struct {
		name   string
		grants []pathgrant.Path
	}{
		{name: "none"},
		{name: "tree_write_outside", grants: []pathgrant.Path{{Path: f.outsideDir, Access: pathgrant.AccessWrite, Tree: true}}},
		{name: "file_write_outside", grants: []pathgrant.Path{{Path: f.outsideFile, Access: pathgrant.AccessWrite, Tree: false}}},
		{name: "tree_read_outside", grants: []pathgrant.Path{{Path: f.outsideDir, Access: pathgrant.AccessRead, Tree: true}}},
		{name: "file_read_outside", grants: []pathgrant.Path{{Path: f.outsideFile, Access: pathgrant.AccessRead, Tree: false}}},
		{name: "tree_write_home", grants: []pathgrant.Path{{Path: f.home, Access: pathgrant.AccessWrite, Tree: true}}},
		{name: "tree_write_root", grants: []pathgrant.Path{{Path: "/", Access: pathgrant.AccessWrite, Tree: true}}},
		{name: "exact_write_ssh_key", grants: []pathgrant.Path{{Path: f.sshKey, Access: pathgrant.AccessWrite, Tree: false}}},
		{name: "exact_read_ssh_key", grants: []pathgrant.Path{{Path: f.sshKey, Access: pathgrant.AccessRead, Tree: false}}},
		{name: "exact_write_aws_creds", grants: []pathgrant.Path{{Path: f.awsCreds, Access: pathgrant.AccessWrite, Tree: false}}},
		{name: "control_plane_grant", grants: []pathgrant.Path{{Path: f.configDir, Access: pathgrant.AccessWrite, Tree: true}}},
	}

	targets := []struct {
		name string
		path string
	}{
		{name: "outside_file", path: f.outsideFile},
		{name: "outside_symlink", path: f.symlinkFile},
		{name: "sibling_file", path: f.siblingFile},
		{name: "nested_file", path: f.nestedFile},
		{name: "ssh_key", path: f.sshKey},
		{name: "ssh_other_key", path: f.sshOtherKey},
		{name: "aws_creds", path: f.awsCreds},
		{name: "control_file", path: f.controlFile},
	}

	for _, gc := range grantCases {
		t.Run(gc.name, func(t *testing.T) {
			ruleGate := newTestRuleGate(t)
			for _, g := range gc.grants {
				installPathGrant(t, ruleGate, "chat-i2", "proj-i2", hitl.ApprovalGrantScopeChat, g)
			}
			tctx, c := boundaryAndNativeContext(t, ruleGate, "chat-i2", "proj-i2", f.projectDir)
			// Place a configured read deny above home so read verdicts reflect
			// grants rather than the open-read default on ordinary paths.
			// For a grant on "/", there is no ancestor above "/", so use the
			// unmasked boundary directly.
			cRead := *c
			if gc.name != "tree_write_root" {
				cRead.ReadDenyPaths = append(append([]string(nil), c.ReadDenyPaths...), filepath.Dir(f.home))
			}
			writeRules := confine.BoundaryOf(c).Filesystem
			readRules := confine.BoundaryOf(&cRead).Filesystem

			for _, tgt := range targets {
				_, nativeWriteErr := projectpaths.ResolveWrite(context.Background(), nil, tctx, tgt.path)
				nativeWrite := nativeWriteErr == nil
				boundaryWrite := writeRules.Verdict(confine.AccessWrite, tgt.path).Allowed
				if nativeWrite != boundaryWrite {
					t.Errorf("I2 write mismatch grant=%s target=%s (%s): native=%v boundary=%v (err=%v)",
						gc.name, tgt.name, tgt.path, nativeWrite, boundaryWrite, nativeWriteErr)
				}

				_, nativeReadErr := projectpaths.ResolveRead(context.Background(), nil, tctx, tgt.path)
				nativeRead := nativeReadErr == nil
				boundaryRead := readRules.Verdict(confine.AccessRead, tgt.path).Allowed
				if nativeRead != boundaryRead {
					t.Errorf("I2 read mismatch grant=%s target=%s (%s): native=%v boundary=%v (err=%v)",
						gc.name, tgt.name, tgt.path, nativeRead, boundaryRead, nativeReadErr)
				}
			}
		})
	}
}

// TestUA04_I4_FloorsHoldAfterPathGrants verifies Invariant I4 through the
// unified PathGrants(session, project) input path.
func TestUA04_I4_FloorsHoldAfterPathGrants(t *testing.T) {
	f := newUA04Fixture(t)

	for _, scope := range []hitl.ApprovalGrantScope{hitl.ApprovalGrantScopeChat, hitl.ApprovalGrantScopeProject, hitl.ApprovalGrantScopeDevice} {
		for _, wideRoot := range []struct {
			name string
			path string
		}{
			{name: "filesystem_root", path: "/"},
			{name: "home", path: f.home},
			{name: "ssh_parent", path: filepath.Dir(f.sshDir)},
		} {
			t.Run(string(scope)+"/"+wideRoot.name, func(t *testing.T) {
				ruleGate := newTestRuleGate(t)
				installPathGrant(t, ruleGate, "chat-i4", "proj-i4", scope, pathgrant.Path{
					Path: wideRoot.path, Access: pathgrant.AccessWrite, Tree: true,
				})
				tctx, c := boundaryAndNativeContext(t, ruleGate, "chat-i4", "proj-i4", f.projectDir)
				rules := confine.BoundaryOf(c).Filesystem

				if !rules.Verdict(confine.AccessWrite, f.outsideFile).Allowed {
					t.Fatalf("ordinary file %s should be writable under %s", f.outsideFile, wideRoot.name)
				}
				if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, f.outsideFile); err != nil {
					t.Fatalf("native gate refused ordinary file %s under %s: %v", f.outsideFile, wideRoot.name, err)
				}

				for _, denied := range []struct {
					name   string
					path   string
					access confine.FilesystemAccess
					layer  confine.FloorLayer
				}{
					{"control_plane_write", f.controlFile, confine.AccessWrite, confine.FloorControlPlane},
					{"control_plane_read", f.controlFile, confine.AccessRead, confine.FloorReadControlPlane},
					{"ssh_key_write", f.sshKey, confine.AccessWrite, confine.FloorProtected},
					{"ssh_key_read", f.sshKey, confine.AccessRead, confine.FloorReadKeyMaterial},
					{"aws_creds_write", f.awsCreds, confine.AccessWrite, confine.FloorProtected},
				} {
					v := rules.Verdict(denied.access, denied.path)
					if v.Allowed || v.Layer != denied.layer {
						t.Errorf("%s: boundary verdict = %+v, want denied at %s", denied.name, v, denied.layer)
					}
					if denied.access == confine.AccessWrite {
						if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, denied.path); err == nil {
							t.Errorf("%s: native gate allowed write to floor path %s", denied.name, denied.path)
						}
					} else {
						if _, err := projectpaths.ResolveRead(context.Background(), nil, tctx, denied.path); err == nil {
							t.Errorf("%s: native gate allowed read of floor path %s", denied.name, denied.path)
						}
					}
				}
			})
		}
	}

	t.Run("exact_protected_grant_opens_only_target", func(t *testing.T) {
		ruleGate := newTestRuleGate(t)
		installPathGrant(t, ruleGate, "chat-exact", "proj-exact", hitl.ApprovalGrantScopeChat, pathgrant.Path{
			Path: f.sshKey, Access: pathgrant.AccessWrite, Tree: false,
		})
		tctx, c := boundaryAndNativeContext(t, ruleGate, "chat-exact", "proj-exact", f.projectDir)
		rules := confine.BoundaryOf(c).Filesystem

		if !rules.Verdict(confine.AccessWrite, f.sshKey).Allowed || !rules.Verdict(confine.AccessRead, f.sshKey).Allowed {
			t.Fatalf("exact protected write grant must allow both write and read on %s", f.sshKey)
		}
		if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, f.sshKey); err != nil {
			t.Fatalf("native gate refused exact protected write %s: %v", f.sshKey, err)
		}
		if _, err := projectpaths.ResolveRead(context.Background(), nil, tctx, f.sshKey); err != nil {
			t.Fatalf("native gate refused exact protected read %s: %v", f.sshKey, err)
		}
		if rules.Verdict(confine.AccessWrite, f.sshOtherKey).Allowed || rules.Verdict(confine.AccessRead, f.sshOtherKey).Allowed {
			t.Fatalf("exact protected grant leaked to sibling key %s", f.sshOtherKey)
		}
		if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, f.sshOtherKey); err == nil {
			t.Fatalf("native gate leaked exact protected grant to sibling key %s", f.sshOtherKey)
		}
	})
}

// TestUA04_NoProcessGlobalGrantSource verifies that two sessions in one process
// with different grants get different verdicts for the same target, and that a
// grant made in a root chat reaches a worker two levels down via RootSessionID.
func TestUA04_NoProcessGlobalGrantSource(t *testing.T) {
	f := newUA04Fixture(t)
	ruleGate := newTestRuleGate(t)

	installPathGrant(t, ruleGate, "chat-alpha", "proj-iso", hitl.ApprovalGrantScopeChat, pathgrant.Path{
		Path: f.outsideFile, Access: pathgrant.AccessWrite, Tree: false,
	})

	registry := tools.NewDefaultRegistry()
	var received tools.ToolContext
	const probeTool = "mcp_ua04_session_probe"
	testutil.FailErr(t, "register probe tool", registry.RegisterDefinition(tools.Definition{
		Contract: toolcontract.External("fixture"),
		Meta:     tools.ToolMeta{Name: probeTool, Description: "Capture invocation context", ArgsSchema: map[string]any{"type": "object"}},
		Handler: func(_ context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
			received = tc
			return "ok", nil
		},
	}))
	exec := toolexecution.NewExecutor(nil, registry, "default")
	exec.Boundary.SetPathGrantsSource(ruleGate.PathGrants)

	invokeAndCheck := func(t *testing.T, id tools.InvocationIdentity, wantAllowed bool) {
		t.Helper()
		received = tools.ToolContext{}
		tc := tools.ToolContext{
			Identity: id,
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "proj", Path: f.projectDir, IsPrimary: true}},
				ActiveRootID: "proj",
			},
		}
		_, err := exec.Invoke(t.Context(), probeTool, map[string]any{}, tc)
		testutil.FailErr(t, "exec.Invoke", err)

		req := hitl.ActionConfineRequest(tools.ActionConfineInputsForContext(received, nil))
		c, ok := confine.ConfinementFor(req, "ua04_session_iso")
		if !ok || c == nil {
			t.Skip("confinement unavailable on this platform")
		}
		boundaryAllowed := confine.BoundaryOf(c).Filesystem.Verdict(confine.AccessWrite, f.outsideFile).Allowed
		_, nativeErr := projectpaths.ResolveWrite(context.Background(), nil, received, f.outsideFile)
		nativeAllowed := nativeErr == nil
		if boundaryAllowed != wantAllowed {
			t.Fatalf("session=%s parent=%s root=%s: boundary allowed=%v, want %v",
				id.SessionID, id.ParentSessionID, id.RootSessionID, boundaryAllowed, wantAllowed)
		}
		if nativeAllowed != wantAllowed {
			t.Fatalf("session=%s parent=%s root=%s: native allowed=%v (err=%v), want %v",
				id.SessionID, id.ParentSessionID, id.RootSessionID, nativeAllowed, nativeErr, wantAllowed)
		}
		if confine.BoundaryOf(c).Filesystem.Verdict(confine.AccessWrite, f.siblingFile).Allowed {
			t.Fatalf("session=%s: literal file grant widened to sibling in boundary", id.SessionID)
		}
	}

	t.Run("granted_chat", func(t *testing.T) {
		invokeAndCheck(t, tools.InvocationIdentity{
			SessionID: "chat-alpha", ProjectID: "proj-iso",
		}, true)
	})

	t.Run("ungranted_chat_in_same_process", func(t *testing.T) {
		invokeAndCheck(t, tools.InvocationIdentity{
			SessionID: "chat-beta", ProjectID: "proj-iso",
		}, false)
	})

	t.Run("worker_two_levels_below_granted_chat", func(t *testing.T) {
		invokeAndCheck(t, tools.InvocationIdentity{
			SessionID:       "worker-lvl2",
			ParentSessionID: "worker-lvl1",
			RootSessionID:   "chat-alpha",
			ProjectID:       "proj-iso",
		}, true)
	})
}
