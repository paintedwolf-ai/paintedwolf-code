package toolcontext

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) Build(ctx context.Context, sess *api.Session, profileID string, machine inject.Machine) (tools.ToolContext, error) {
	tctx, err := m.buildSourceContext(ctx, sess, profileID)
	if err != nil {
		return tools.ToolContext{}, err
	}
	return m.bindExecutionContext(ctx, sess, profileID, machine, tctx)
}
func (m *Service) buildSourceContext(ctx context.Context, sess *api.Session, profileID string) (tools.ToolContext, error) {
	if err := m.profiles.CheckProjectCatalog(ctx, sess); err != nil {
		return tools.ToolContext{}, err
	}
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "",
		SessionID: "",
		Agent:     profileID}, Source: tools.InvocationSource{ActiveRootID: "",
		SourceWorkspaceKind: api.SourceWorkspaceKindProject}, Turn: tools.InvocationTurn{ToolAccess: m.profiles.ResolveToolAccess(ctx, sess)},
	}
	if sess != nil {
		tctx.Identity.SessionID = sess.ID
		tctx.Identity.ParentSessionID = sess.ParentSessionID
		if m != nil && (m.sessionStore != nil && m.transcriptStore != nil) {
			tctx.Identity.RootSessionID = sessiontree.RootID(ctx, m.sessionStore, sess.ID)
		}
		if tctx.Identity.RootSessionID == "" {
			tctx.Identity.RootSessionID = sess.ID
		}
		tctx.Identity.ProjectID = sess.ProjectID
		tctx.Source.ActiveRootID = sess.WorkspaceRootID
		// Context rebuilds read the same turn ordinal the ledger records.
		if m != nil && (m.sessionStore != nil && m.transcriptStore != nil) {
			if turnSource, err := m.transcriptStore.ReadSourceTurn(ctx, sess.ID, 0); err == nil {
				tctx.Identity.UserTurn = turnSource.Number
			}
		}
	}
	if m != nil && m.loopbackProv != nil {
		tctx.Local.LoopbackObserver = m.loopbackProv
	}
	if m != nil && m.projects != nil && tctx.Identity.ProjectID != "" {
		// The view precedes the roots it qualifies, so a change between them
		// reads as later than this context.
		tctx.Source.RootHistory = m.workspace.RootHistory().View(tctx.Identity.ProjectID)
		roots, err := m.workspace.Roots(ctx, sess)
		if err != nil {
			return tools.ToolContext{}, err
		}
		tctx.Source.Roots = roots
		base, err := m.projects.Get(ctx, tctx.Identity.ProjectID)
		if err != nil {
			return tools.ToolContext{}, err
		}
		if len(base.SourceRoots()) > 0 {
			projectID := tctx.Identity.ProjectID
			tctx.Files.ResolveProtectedAttachment = func(ctx context.Context, name string) (string, error) {
				current, err := m.projects.Get(ctx, projectID)
				if err != nil {
					return "", err
				}
				path, _, err := projectpaths.ResolveProtectedAttachmentPath(current.SourceRoots(), name, false)
				return path, err
			}
		}
		if outside, ok := base.OutsideRef(); ok {
			tctx.Source.OutsideRoot = outside
		}
		binding, bound, err := m.workspace.Binding(ctx, sess)
		if err != nil {
			return tools.ToolContext{}, err
		}
		if bound {
			workspace := project.WithWorktree(base, binding)
			tctx.Source.ProjectSourceBranch = workspace.SourceBranch
			tctx.Source.ProjectRootBranches = workspace.RootBranches
		}

	}
	if len(tctx.Source.Roots) > 0 && tctx.Source.ActiveRootID == "" {
		if r, err := projectroot.PrimaryRoot(tctx.Source.Roots); err == nil {
			tctx.Source.ActiveRootID = r.ID
		}
	}
	if m != nil && tctx.Identity.ProjectID != "" {
		tctx.Host.HostDataDir = project.HostDataDir(m.dataDir, tctx.Identity.ProjectID)
	}
	if m != nil {
		tctx.Source.EditorDocuments = m.editorDocuments
	}
	return tctx, nil
}
func (m *Service) bindExecutionContext(ctx context.Context, sess *api.Session, profileID string, machine inject.Machine, tctx tools.ToolContext) (tools.ToolContext, error) {
	if m != nil {
		tctx.Host.MaxToolSpillBytes = m.limits.Effective(ctx, sess).MaxToolSpillBytes
		tctx.Host.ModelContextWindow = m.limits.Compaction(ctx, sess).ModelContextWindow
		tctx.Source.MutationRecorder = m.captures
		tctx.Source.SourceLedger = m.SourceLedger
		tctx.Source.OutsideReads = m.outsideReads
		tctx.Source.History = m.history
		tctx.Source.Commands = m.commands
		tctx.Source.GitMutations = m.gitMutations
		tctx.Source.Observations = m.observations
		tctx.Source.SourceMutations = m.sourceMutations
		tctx.Source.CheckoutUsage = m.checkoutUsage

		tctx.Effects.CredentialFiles = m.CredentialFiles
		directories, err := m.execution.SessionDirectories(ctx, sess)
		if err != nil {
			return tools.ToolContext{}, err
		}
		tctx.Host.SessionScratchDir, tctx.Host.SessionOutputDir = directories.Scratch, directories.Output
		tctx.Host.SessionScratchExportMetaDir = directories.ExportMeta
		tctx.Host.SessionOutputViews = m.outputViews
		if withheld := m.withheldPaths; withheld != nil {
			projectID, projectDir := tctx.Identity.ProjectID, tctx.ActiveRootPath()
			tctx.Host.WithheldPaths = func(ctx context.Context) tools.PathWithheld {
				return withheld(ctx, projectID, projectDir)
			}
		}
		if m.sourceNavDisabled != nil {
			tctx.Host.SourceNavDisabled = m.sourceNavDisabled(ctx, tctx.Identity.SessionID)
		}
		if directories.Scratch != "" && directories.ExportMeta != "" {
			tctx.Host.ScratchExport = m.scratchExport
			// Always install an explicit write-door authorizer (never nil):
			// verify root effective mode dynamically via sessionStore (not just
			// the local session row) so a worker under an Ask root is denied
			// even if its own row says Agent.
			sessionID := ""
			if sess != nil {
				sessionID = sess.ID
			}
			sessionStore := m.sessionStore
			tctx.Host.AuthorizeScratchWrite = func(authCtx context.Context, _ scratch.Destination) error {
				if sessionID == "" || sessionStore == nil {
					return scratchexport.ErrWriteNotAuthorized
				}
				if resolver, ok := sessionStore.(interface {
					ResolveEffectiveMode(context.Context, string) (sessionstore.RootAuthority, error)
				}); ok && resolver != nil {
					rootAuth, authErr := resolver.ResolveEffectiveMode(authCtx, sessionID)
					if authErr != nil || rootAuth.RootSessionID == "" || rootAuth.Mode != api.SessionModeAgent {
						return scratchexport.ErrWriteNotAuthorized
					}
					return nil
				}
				rootID := sessiontree.RootID(authCtx, sessionStore, sessionID)
				if rootID == "" {
					return scratchexport.ErrWriteNotAuthorized
				}
				rootSess, rootErr := sessionStore.Get(authCtx, rootID)
				if rootErr != nil || rootSess == nil || rootSess.Mode != api.SessionModeAgent {
					return scratchexport.ErrWriteNotAuthorized
				}
				return nil
			}
		}
		tctx.Host.Databases = m.workspace.DatabaseFrame(ctx, sess, tctx.ProfileID())
	}
	m.attachRepoSizeFact(ctx, &tctx)
	m.AttachSkillReadRoots(ctx, sess, profileID, machine, &tctx)
	return tctx, nil
}

// AttachSkillReadRoots derives confinement read roots from the compiled machine or effective skills.
func (m *Service) AttachSkillReadRoots(
	ctx context.Context,
	sess *api.Session,
	profileID string,
	machine inject.Machine,
	tctx *tools.ToolContext,
) {
	if m == nil || tctx == nil {
		return
	}
	if machine.Compiled() {
		tctx.Files.ReadRoots = append([]string(nil), machine.ReadRoots...)
		return
	}
	roots := make([]string, 0, len(tctx.Source.Roots))
	for _, r := range tctx.Source.Roots {
		if path := strings.TrimSpace(r.Path); path != "" {
			roots = append(roots, path)
		}
	}
	loaded, _ := m.profiles.EffectiveSkillsForProfile(ctx, sess, profileID, roots)
	if len(loaded) == 0 {
		return
	}
	tctx.Files.ReadRoots = profiles.SkillReadRoots(loaded)
}

// attachRepoSizeFact reads the progressive brief without waiting; unavailable counts stay unknown.
func (m *Service) attachRepoSizeFact(ctx context.Context, tctx *tools.ToolContext) {
	if m == nil || tctx == nil || m.repoProvider == nil {
		return
	}
	root := tctx.ActiveRootPath()
	if root == "" {
		return
	}
	brief, err := m.repoProvider.Brief(ctx, root)
	if err != nil || brief == nil {
		return
	}
	tctx.Source.RepoFileCount = brief.FileCount
	tctx.Source.RepoFileCountKnown = true
	if len(brief.Layout.TopLevel) > 0 {
		tctx.Source.RepoTopLevel = append([]string(nil), brief.Layout.TopLevel...)
	}
}
