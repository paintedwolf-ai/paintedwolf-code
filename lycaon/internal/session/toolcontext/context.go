package toolcontext

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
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
		if err := m.bindRoots(ctx, sess, &tctx); err != nil {
			return tools.ToolContext{}, err
		}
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
	if m != nil && tctx.Identity.ProjectID != "" {
		tctx.Host.HostDataDir = project.HostDataDir(m.dataDir, tctx.Identity.ProjectID)
	}
	if m != nil {
		tctx.Source.EditorDocuments = m.editorDocuments
	}
	return tctx, nil
}

// bindRoots gives the context the session's folders and the active one.
func (m *Service) bindRoots(ctx context.Context, sess *api.Session, tctx *tools.ToolContext) error {
	roots, err := m.workspace.Roots(ctx, sess)
	if err != nil {
		return err
	}
	tctx.Source.Roots, tctx.Source.ActiveRootID = roots, sess.WorkspaceRootID
	if len(roots) > 0 && tctx.Source.ActiveRootID == "" {
		if r, err := projectroot.PrimaryRoot(roots); err == nil {
			tctx.Source.ActiveRootID = r.ID
		}
	}
	return nil
}

// Current is a call's context with the folders that its project has now. A worker
// keeps the folders of its own workspace. The mode needs no second look: a call
// keeps the one it began in, and a started Agent chat never turns to Ask.
func (m *Service) Current(ctx context.Context, tctx tools.ToolContext) (tools.ToolContext, error) {
	sess, err := m.sessionStore.Get(ctx, tctx.Identity.SessionID)
	if err != nil {
		return tctx, err
	}
	if sess.IsWorkerChild() || m.projects == nil || sess.ProjectID == "" {
		return tctx, nil
	}
	err = m.bindRoots(ctx, sess, &tctx)
	return tctx, err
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
		tctx.Host.Databases = m.workspace.DatabaseFrame(ctx, sess, tctx.ProfileID())
		tctx.Host.BindRecordReadersForReach = m.recordReadersForReach
		tctx.Host.BindRecords = m.recordBinding(sess)
	}
	m.attachRepoSizeFact(ctx, &tctx)
	m.AttachSkillReadRoots(ctx, sess, profileID, machine, &tctx)
	return tctx, nil
}

// recordBinding binds worker lineage first, because readers scope their rows by it.
func (m *Service) recordBinding(sess *api.Session) func(context.Context, *tools.ToolContext) error {
	return func(ctx context.Context, tctx *tools.ToolContext) error {
		if err := m.bindWorkerSubtree(ctx, sess, tctx); err != nil {
			return err
		}
		if len(m.rootRecordBinders) > 0 {
			call := *tctx
			tctx.Host.RootRecordReaders = func(rootID, incarnation string) *recordrelations.Readers {
				readers := &recordrelations.Readers{}
				for _, bind := range m.rootRecordBinders {
					bind(ctx, call, rootID, incarnation, readers)
				}
				return readers
			}
		}
		if len(m.recordReaderBinders) == 0 {
			return nil
		}
		readers := &recordrelations.Readers{}
		if tctx.Host.RecordReaders != nil {
			*readers = *tctx.Host.RecordReaders
		}
		for _, bind := range m.recordReaderBinders {
			bind(ctx, *tctx, readers)
		}
		tctx.Host.RecordReaders = readers
		return nil
	}
}

// RecordTopology derives record authority for sess using the same worker-subtree
// binding and recordaccess.Topology function used during tool execution.
func (m *Service) RecordTopology(ctx context.Context, sess *api.Session, roots []projectroot.RootRef) (recordrelations.Topology, error) {
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: roots},
	}
	if sess != nil {
		tctx.Identity.SessionID = sess.ID
		tctx.Identity.ParentSessionID = sess.ParentSessionID
		if m != nil && m.sessionStore != nil && m.transcriptStore != nil {
			tctx.Identity.RootSessionID = sessiontree.RootID(ctx, m.sessionStore, sess.ID)
		}
		if tctx.Identity.RootSessionID == "" {
			tctx.Identity.RootSessionID = sess.ID
		}
	}
	if err := m.bindWorkerSubtree(ctx, sess, &tctx); err != nil {
		return recordrelations.Topology{}, err
	}
	return recordaccess.Topology(tctx), nil
}

// bindWorkerSubtree populates authoritative descendant worker and child session
// identities for non-worker sessions from the worker ledger.
func (m *Service) bindWorkerSubtree(ctx context.Context, sess *api.Session, tctx *tools.ToolContext) error {
	if m == nil || m.workers == nil || sess == nil || sess.IsWorkerChild() || strings.TrimSpace(sess.ID) == "" {
		return nil
	}
	queue := []string{strings.TrimSpace(sess.ID)}
	visited := map[string]bool{queue[0]: true}
	var children map[string]string
	for len(queue) > 0 {
		parentID := queue[0]
		queue = queue[1:]
		tasks, err := m.workers.ListBySession(ctx, sess.ProjectID, parentID)
		if err != nil {
			return err
		}
		for _, task := range tasks {
			wid := strings.TrimSpace(task.WorkerRecordID)
			csid := strings.TrimSpace(task.ChildSessionID)
			if wid != "" {
				if children == nil {
					children = map[string]string{}
				}
				children[wid] = csid
			}
			if csid != "" && !visited[csid] {
				visited[csid] = true
				queue = append(queue, csid)
			}
		}
	}
	tctx.Host.ChildWorkerSessions = children
	return nil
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
