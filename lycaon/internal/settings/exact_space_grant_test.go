package settings

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExactEdgeWhitespaceFileAndFolderGrants(t *testing.T) {
	outside := pathgrant.Canonical(t.TempDir())
	projectDir := pathgrant.Canonical(t.TempDir())
	plainFile := filepath.Join(outside, "a")
	spaceFile := filepath.Join(outside, "a ")
	plainDir := filepath.Join(outside, "d")
	spaceDir := filepath.Join(outside, "d ")
	for _, f := range []string{plainFile, spaceFile} {
		testutil.FailErr(t, "write file", os.WriteFile(f, []byte("ok"), 0o600))
	}
	for _, d := range []string{plainDir, spaceDir} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(d, 0o700))
		testutil.FailErr(t, "write child", os.WriteFile(filepath.Join(d, "child.txt"), []byte("ok"), 0o600))
	}

	// Confine protected-path grants keep exact edge whitespace.
	if got := confine.NewProtectedPathGrant(spaceFile); got.ApprovedPath != spaceFile || got.ResolvedPath != spaceFile {
		t.Fatalf("NewProtectedPathGrant(%q) = %+v, want exact path", spaceFile, got)
	}
	if got := confine.NewProtectedPathGrantWithTree(spaceDir, true); got.ApprovedPath != spaceDir || got.ResolvedPath != spaceDir || !got.Subtree {
		t.Fatalf("NewProtectedPathGrantWithTree(%q) = %+v, want exact path", spaceDir, got)
	}

	fileAction := func(target string) hitl.ProposedAction {
		return hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool:  "write",
				Files: []string{target},
				Args:  map[string]any{"path": target},
			},
			Scope: hitl.ActionScope{
				SessionID:  "chat-1",
				ProjectID:  "proj-1",
				ProjectDir: projectDir,
			},
			Execution: hitl.ActionExecution{
				Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy, Roots: []string{projectDir}},
			},
		}
	}

	for _, tc := range []struct {
		name  string
		allow string
		deny  string
		tree  bool
		probe string
	}{
		{name: "file", allow: spaceFile, deny: plainFile, tree: false, probe: spaceFile},
		{name: "folder", allow: spaceDir, deny: plainDir, tree: true, probe: filepath.Join(spaceDir, "child.txt")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storePath := filepath.Join(t.TempDir(), "approvals.yaml")
			store, err := NewApprovalStoreAt(storePath)
			testutil.FailErr(t, "NewApprovalStoreAt", err)
			testutil.FailErr(t, "PutGlobal balanced", store.PutGlobal(ApprovalConfig{Posture: gate.PostureBalanced}))
			approvalGate := NewRuleApprovalGate(store, emptySources()).(*RuleApprovalGate)

			exists := true
			// 1. Once (unpersisted PathAccessPlan / ProtectedPathGrant)
			if tc.tree {
				subj, err := pathgrant.FileToolSubject("write", tc.allow, pathgrant.AccessWrite, &exists)
				testutil.FailErr(t, "FileToolSubject", err)
				subj.Folder = true
				plan, err := hitl.PathAccessPlan([]pathgrant.Subject{subj}, fileAction(tc.allow), hitl.WithPathDecision(askDecision(api.GateOutsideRootsWrite)))
				testutil.FailErr(t, "PathAccessPlan", err)
				foundGrant := false
				for _, opt := range plan.Options {
					for _, auth := range opt.Authority {
						if auth.Grant != nil && auth.Grant.Predicate.Path != nil {
							if auth.Grant.Predicate.Path.Path == tc.allow {
								foundGrant = true
							}
							if auth.Grant.Predicate.Path.Path == tc.deny {
								t.Fatalf("plan option trimmed %q into %q", tc.allow, tc.deny)
							}
						}
					}
				}
				if !foundGrant {
					t.Fatalf("plan options did not preserve exact path %q: %+v", tc.allow, plan.Options)
				}
			} else {
				offers, offerErr := GrantedPathOffers(fileAction(tc.allow), gate.FileTarget{Path: tc.allow, Mode: gate.ModeWrite, Exists: &exists}, askDecision(api.GateOutsideRootsWrite), nil)
				testutil.FailErr(t, "offer once", offerErr)
				if len(offers) == 0 || offers[0].Grant.Predicate.Path == nil || offers[0].Grant.Predicate.Path.Path != tc.allow {
					t.Fatalf("once offer did not preserve exact path %q: %+v", tc.allow, offers)
				}
			}

			// 2. Session grant
			sessionGrant := hitl.ApprovalGrant{
				ID:        "sess-" + tc.name,
				Scope:     hitl.ApprovalGrantScopeChat,
				ProjectID: "proj-1", ProjectDir: projectDir, ChatSessionID: "chat-1",
				Title: "Allow " + tc.allow, Coverage: tc.allow,
				Predicate: hitl.ApprovalGrantPredicate{
					Category: hitl.ApprovalGrantCategoryPath,
					Pattern:  tc.allow,
					Path:     &pathgrant.Path{Path: tc.allow, Access: pathgrant.AccessWrite, Tree: tc.tree},
				},
			}
			applied, err := approvalGate.ApplyGrant(sessionGrant)
			testutil.FailErr(t, "ApplyGrant session", err)
			if !applied {
				t.Fatal("session grant was not applied")
			}
			if !approvalGate.GrantCovers(fileAction(tc.probe)) {
				t.Fatalf("session grant must cover %q", tc.probe)
			}
			if approvalGate.GrantCovers(fileAction(tc.deny)) {
				t.Fatalf("session grant for %q must not cover %q", tc.allow, tc.deny)
			}
			found := false
			for _, g := range approvalGate.PathGrants("chat-1", "proj-1") {
				if g.Path == tc.allow {
					found = true
				}
				if g.Path == tc.deny {
					t.Fatalf("session PathGrants trimmed %q into %q", tc.allow, tc.deny)
				}
			}
			if !found {
				t.Fatalf("session PathGrants missing exact %q", tc.allow)
			}

			// 3. Permanent (device) grant with reload from disk
			permStorePath := filepath.Join(t.TempDir(), "perm-approvals.yaml")
			permStore, err := NewApprovalStoreAt(permStorePath)
			testutil.FailErr(t, "NewApprovalStoreAt perm", err)
			testutil.FailErr(t, "PutGlobal perm", permStore.PutGlobal(ApprovalConfig{Posture: gate.PostureBalanced}))
			permGate := NewRuleApprovalGate(permStore, emptySources()).(*RuleApprovalGate)
			permGrant := sessionGrant
			permGrant.ID = "perm-" + tc.name
			permGrant.Scope = hitl.ApprovalGrantScopeDevice
			permGrant.GrantedByPersonID = testutil.HostOwner().ID
			applied, err = permGate.ApplyGrant(permGrant)
			testutil.FailErr(t, "ApplyGrant permanent", err)
			if !applied {
				t.Fatal("permanent grant was not applied")
			}

			reloadedStore, err := NewApprovalStoreAt(permStorePath)
			testutil.FailErr(t, "reload ApprovalStoreAt", err)
			reloadedGate := NewRuleApprovalGate(reloadedStore, emptySources()).(*RuleApprovalGate)
			if !reloadedGate.GrantCovers(fileAction(tc.probe)) {
				t.Fatalf("reloaded permanent grant must cover %q", tc.probe)
			}
			if reloadedGate.GrantCovers(fileAction(tc.deny)) {
				t.Fatalf("reloaded permanent grant for %q must not cover %q", tc.allow, tc.deny)
			}
			found = false
			for _, g := range reloadedGate.PathGrants("chat-other", "proj-1") {
				if g.Path == tc.allow {
					found = true
				}
				if g.Path == tc.deny {
					t.Fatalf("reloaded PathGrants trimmed %q into %q", tc.allow, tc.deny)
				}
			}
			if !found {
				t.Fatalf("reloaded PathGrants missing exact %q", tc.allow)
			}

			// 4. Exact-action predicate and escape check keep edge whitespace distinct.
			allowPred := GrantPredicateForAction(fileAction(tc.allow))
			denyPred := GrantPredicateForAction(fileAction(tc.deny))
			if allowPred.Pattern != tc.allow || denyPred.Pattern != tc.deny || allowPred.Pattern == denyPred.Pattern {
				t.Fatalf("GrantPredicateForAction collapsed edge whitespace: allow=%q deny=%q", allowPred.Pattern, denyPred.Pattern)
			}
			if !PathEscapesRoots([]string{projectDir}, tc.allow) {
				t.Fatalf("PathEscapesRoots must treat %q as outside %q", tc.allow, projectDir)
			}
			if PathEscapesRoots([]string{tc.allow}, tc.probe) {
				t.Fatalf("PathEscapesRoots must treat %q as inside %q", tc.probe, tc.allow)
			}
			if !PathEscapesRoots([]string{tc.deny}, tc.probe) {
				t.Fatalf("PathEscapesRoots must not treat %q as inside %q", tc.probe, tc.deny)
			}
		})
	}
}

func TestTrailingSpaceProjectDirNormalizedGrantAndSurfaceGate(t *testing.T) {
	base := pathgrant.Canonical(t.TempDir())
	plainProj := filepath.Join(base, "p")
	spaceProj := filepath.Join(base, "p ")
	for _, d := range []string{plainProj, spaceProj} {
		testutil.FailErr(t, "mkdir project", os.MkdirAll(d, 0o700))
	}

	// normalizeApprovalConfig preserves ProjectDir with trailing space so relative
	// path grants resolve inside "/p " rather than "/p".
	cfg := normalizeApprovalConfig(ApprovalConfig{
		Grants: []ApprovalGrant{{
			ID:         "grant-space-proj",
			Scope:      hitl.ApprovalGrantScopeProject,
			Category:   ApprovalCategoryPath,
			Pattern:    "sub/file.txt",
			ProjectID:  "proj-space",
			ProjectDir: spaceProj,
		}},
	})
	if len(cfg.Grants) != 1 || cfg.Grants[0].ProjectDir != spaceProj {
		t.Fatalf("normalized grants = %+v, want ProjectDir=%q", cfg.Grants, spaceProj)
	}
	wantTarget := filepath.Join(spaceProj, "sub", "file.txt")
	if cfg.Grants[0].Pattern != wantTarget || cfg.Grants[0].Path == nil || cfg.Grants[0].Path.Path != wantTarget {
		t.Fatalf("relative pattern resolved against wrong project dir: %+v, want %q", cfg.Grants[0], wantTarget)
	}

	// ProjectSurfaceGate.PathApplies keeps trailing spaces in rootPath instead of
	// trimming them onto a different project folder.
	surfaces := newPathGate(t,
		trustProjectAt("proj-plain", plainProj, false),
		trustProjectAt("proj-space", spaceProj, true),
	)
	appliesSpace, err := surfaces.PathApplies(t.Context(), filepath.Join(spaceProj, "a.txt"))
	testutil.FailErr(t, "PathApplies space project", err)
	if !appliesSpace {
		t.Fatalf("PathApplies(%q) = false, want true", spaceProj)
	}
	appliesSpaceDir, err := surfaces.PathApplies(t.Context(), spaceProj)
	testutil.FailErr(t, "PathApplies space project root", err)
	if !appliesSpaceDir {
		t.Fatalf("PathApplies(%q) = false, want true", spaceProj)
	}
	appliesPlain, err := surfaces.PathApplies(t.Context(), plainProj)
	testutil.FailErr(t, "PathApplies plain project root", err)
	if appliesPlain {
		t.Fatalf("PathApplies(%q) = true, want false", plainProj)
	}
}
