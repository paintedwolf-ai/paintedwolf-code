package toolexecution_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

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

func installPathGrant(t *testing.T, gate *settings.RuleApprovalGate, sessionID, projectID string, scope hitl.ApprovalGrantScope, p pathgrant.Path) {
	t.Helper()
	canonical := pathgrant.Canonical(p.Path)
	p.Path = canonical
	grant := hitl.ApprovalGrant{
		ID:            hitl.ApprovalGrantID(scope, hitl.ApprovalGrantCategoryPath, canonical, projectID, sessionID, hitl.ApprovalGrantWitness{}, nil),
		Scope:         scope,
		ChatSessionID: sessionID,
		ProjectID:     projectID,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath,
			Pattern:  canonical,
			Path:     &p,
		},
	}
	_, err := gate.ApplyGrant(grant)
	testutil.FailErr(t, "ApplyGrant", err)
}

func boundaryAndNativeContext(t *testing.T, gate *settings.RuleApprovalGate, sessionID, projectID, projectDir string) (tools.ToolContext, *confine.Confinement) {
	t.Helper()
	grants := gate.PathGrants(sessionID, projectID)
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: projectID},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "proj", Path: projectDir, IsPrimary: true}},
			ActiveRootID: "proj",
		},
		Files: tools.InvocationFiles{
			PathGrants:       grants,
			PathGrantsSource: gate.PathGrants,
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
			gate := newTestRuleGate(t)
			for _, g := range gc.grants {
				installPathGrant(t, gate, "chat-i2", "proj-i2", hitl.ApprovalGrantScopeChat, g)
			}
			tctx, c := boundaryAndNativeContext(t, gate, "chat-i2", "proj-i2", f.projectDir)
			// Add a configured read deny on outsideDir so read verdicts reflect
			// grants rather than the open-read default on ordinary paths.
			cRead := *c
			cRead.ReadDenyPaths = append(append([]string(nil), c.ReadDenyPaths...), f.outsideDir)
			writeRules := confine.BoundaryOf(c).Filesystem
			readRules := confine.BoundaryOf(&cRead).Filesystem

			for _, tgt := range targets {
				// Write verdict agreement
				_, nativeWriteErr := projectpaths.ResolveWrite(context.Background(), nil, tctx, tgt.path)
				nativeWrite := nativeWriteErr == nil
				boundaryWrite := writeRules.Verdict(confine.AccessWrite, tgt.path).Allowed
				if nativeWrite != boundaryWrite {
					t.Errorf("I2 write mismatch grant=%s target=%s (%s): native=%v boundary=%v (err=%v)",
						gc.name, tgt.name, tgt.path, nativeWrite, boundaryWrite, nativeWriteErr)
				}

				// Read verdict agreement (skip aws_creds for read because credential
				// files outside key-material are readable by default in confine).
				if tgt.name == "aws_creds" {
					continue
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
// unified PathGrants(session, project) input path: wide grants on /, home, and
// a folder holding ~/.ssh never open control-plane or protected-layer paths;
// a protected path opens only by an exact grant on that path (with write
// implying read per D6).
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
				gate := newTestRuleGate(t)
				installPathGrant(t, gate, "chat-i4", "proj-i4", scope, pathgrant.Path{
					Path: wideRoot.path, Access: pathgrant.AccessWrite, Tree: true,
				})
				tctx, c := boundaryAndNativeContext(t, gate, "chat-i4", "proj-i4", f.projectDir)
				rules := confine.BoundaryOf(c).Filesystem

				// Ordinary file under the wide grant opens.
				if !rules.Verdict(confine.AccessWrite, f.outsideFile).Allowed {
					t.Fatalf("ordinary file %s should be writable under %s", f.outsideFile, wideRoot.name)
				}
				if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, f.outsideFile); err != nil {
					t.Fatalf("native gate refused ordinary file %s under %s: %v", f.outsideFile, wideRoot.name, err)
				}

				// Floors stay closed in both boundary and native gate.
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

	// Exact protected write grant opens only that key (both write and read per D6),
	// leaving sibling keys and control plane closed.
	t.Run("exact_protected_grant_opens_only_target", func(t *testing.T) {
		gate := newTestRuleGate(t)
		installPathGrant(t, gate, "chat-exact", "proj-exact", hitl.ApprovalGrantScopeChat, pathgrant.Path{
			Path: f.sshKey, Access: pathgrant.AccessWrite, Tree: false,
		})
		tctx, c := boundaryAndNativeContext(t, gate, "chat-exact", "proj-exact", f.projectDir)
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

// TestUA04_NoProcessGlobalGrantSource verifies that no process-global grant
// source remains: two sessions in one process with different grants get
// different verdicts for the same target in both the native gate and the
// command boundary.
func TestUA04_NoProcessGlobalGrantSource(t *testing.T) {
	f := newUA04Fixture(t)
	gate := newTestRuleGate(t)

	// Install a write grant for chat-alpha only (NOT chat-beta).
	installPathGrant(t, gate, "chat-alpha", "proj-iso", hitl.ApprovalGrantScopeChat, pathgrant.Path{
		Path: f.outsideFile, Access: pathgrant.AccessWrite, Tree: false,
	})

	// Wire a toolexecution.Boundary backed by gate.PathGrants.
	exec := toolexecution.NewExecutor(nil, tools.NewRegistry(), "default")
	exec.Boundary.SetPathGrantsSource(gate.PathGrants)

	tctxAlpha, cAlpha := boundaryAndNativeContext(t, gate, "chat-alpha", "proj-iso", f.projectDir)
	tctxBeta, cBeta := boundaryAndNativeContext(t, gate, "chat-beta", "proj-iso", f.projectDir)

	// Session alpha: allowed in both boundary and native gate.
	if !confine.BoundaryOf(cAlpha).Filesystem.Verdict(confine.AccessWrite, f.outsideFile).Allowed {
		t.Fatal("chat-alpha boundary denied its own file write grant")
	}
	if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctxAlpha, f.outsideFile); err != nil {
		t.Fatalf("chat-alpha native gate denied its own file write grant: %v", err)
	}
	// Sibling stays denied for alpha because it is a literal file grant.
	if confine.BoundaryOf(cAlpha).Filesystem.Verdict(confine.AccessWrite, f.siblingFile).Allowed {
		t.Fatal("chat-alpha literal file grant widened to sibling in boundary")
	}

	// Session beta: denied in both boundary and native gate for the same target.
	if confine.BoundaryOf(cBeta).Filesystem.Verdict(confine.AccessWrite, f.outsideFile).Allowed {
		t.Fatal("chat-beta boundary inherited chat-alpha's grant")
	}
	if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctxBeta, f.outsideFile); err == nil {
		t.Fatal("chat-beta native gate inherited chat-alpha's grant")
	}
	_ = exec
}
