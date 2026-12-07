package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/grantedpath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type rejectingAgreementCheckpoints struct {
	unusedWriteRootCheckpoints
}

func (rejectingAgreementCheckpoints) RequestCheckpoint(context.Context, hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{Status: hitl.DecisionStatusRejected}, nil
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
		// Evidence §3 probe rows that previously disagreed:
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
		// Additional cases: missing paths and negative controls.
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
			const (
				sessionID = "sess-agree"
				projectID = "proj-agree"
			)

			// 1. Settings lease gate (write_root for tree grants, exact path for file grants).
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "NewApprovalStoreAt", err)
			gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			now := time.Now().UTC()

			var settingsVerdict bool
			if tc.tree {
				_, err := gate.ApplyGrant(hitl.ApprovalGrant{
					ID:            "g-wr",
					Scope:         hitl.ApprovalGrantScopeChat,
					ChatSessionID: sessionID,
					ProjectID:     projectID,
					ProjectDir:    projectDir,
					Predicate: hitl.ApprovalGrantPredicate{
						Category: string(settings.ApprovalCategoryWriteRoot),
						Pattern:  tc.grantPath,
					},
					GrantedAt: now,
				})
				testutil.FailErr(t, "ApplyGrant write_root", err)
				settingsVerdict = gate.GrantCovers(hitl.ProposedAction{
					Invocation: hitl.ActionInvocation{
						Tool: "write_root",
						Args: map[string]any{"proposed_write_root": tc.target},
					},
					Scope: hitl.ActionScope{
						SessionID:  sessionID,
						ProjectID:  projectID,
						ProjectDir: projectDir,
					},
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
						Pattern:  tc.grantPath,
					},
					GrantedAt: now,
				})
				testutil.FailErr(t, "ApplyGrant exact path", err)
				settingsVerdict = gate.GrantCovers(hitl.ProposedAction{
					Invocation: hitl.ActionInvocation{
						Tool:  "write",
						Files: []string{tc.target},
					},
					Scope: hitl.ActionScope{
						SessionID:  sessionID,
						ProjectID:  projectID,
						ProjectDir: projectDir,
					},
				})
			}

			// 2. Native gate (grantedpath.Runtime + projectpaths.ResolveWrite).
			gpRT := grantedpath.NewRuntime()
			_, err = gpRT.Grant(sessionID, grantedpath.Grant{
				ID:   "g-native",
				Path: tc.grantPath,
				Mode: grantedpath.ModeWrite,
				Tree: tc.tree,
			})
			testutil.FailErr(t, "grantedpath.Runtime.Grant", err)
			_, gpVerdict := gpRT.Covers(sessionID, projectID, tc.target, grantedpath.ModeWrite)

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
			_, ppErr := projectpaths.ResolveWrite(t.Context(), nil, tctx, tc.target)
			nativeGateVerdict := ppErr == nil

			// 3. Confine boundary matcher.
			var boundaryVerdict bool
			if tc.tree {
				boundaryVerdict = confine.PathWithinRoots(pathgrant.Canonical(tc.target), []string{pathgrant.Canonical(tc.grantPath)})
			} else {
				boundaryVerdict = confine.PathEqual(pathgrant.Canonical(tc.target), pathgrant.Canonical(tc.grantPath))
			}

			// 4. Write-root runtime broker (for tree grants; exact file grants are
			// checked via pathgrant.Covers in the broker only for protected paths,
			// while ordinary write_root grants are tree grants).
			brokerVerdict := tc.want
			if tc.tree {
				wrRT := approvalstate.NewSandboxPathGrantRuntime()
				wrRT.GrantSessionWriteRoot(sessionID, tc.grantPath)
				broker := &WriteRootCheckpointBroker{
					Checkpoints: rejectingAgreementCheckpoints{},
					Runtime:     wrRT,
				}
				res, err := broker.Authorize(context.Background(), command.SandboxWriteRootAsk{
					SessionID:         sessionID,
					ProjectID:         projectID,
					ProjectDir:        projectDir,
					ProposedWriteRoot: tc.target,
				})
				testutil.FailErr(t, "WriteRootCheckpointBroker.Authorize", err)
				brokerVerdict = res.Authorized
			}

			if settingsVerdict != tc.want || gpVerdict != tc.want || nativeGateVerdict != tc.want || boundaryVerdict != tc.want || brokerVerdict != tc.want {
				t.Fatalf("gate disagreement for %s (want=%v): settings=%v grantedpath=%v projectpaths=%v boundary=%v broker=%v",
					tc.name, tc.want, settingsVerdict, gpVerdict, nativeGateVerdict, boundaryVerdict, brokerVerdict)
			}
		})
	}

	// Pre-UA03 stored grant compatibility: a durable grant already persisted in
	// non-canonical alias spelling must still cover canonical targets.
	t.Run("pre-UA03 non-canonical stored durable grant still matches", func(t *testing.T) {
		store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
		testutil.FailErr(t, "NewApprovalStoreAt", err)
		_, err = store.UpsertGlobalGrant(settings.ApprovalGrant{
			ID:        "legacy-wr",
			Scope:     hitl.ApprovalGrantScopeDevice,
			Category:  settings.ApprovalCategoryWriteRoot,
			Pattern:   exchangeAlias,
			GrantedAt: time.Now().UTC(),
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
