package command

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// commandWindowCloseBudget bounds the inline pass a close runs when watcher
// coverage is incomplete.
const commandWindowCloseBudget = 45 * time.Second

// commandWindow is one dispatch's observation window; a nil handle makes
// every method a no-op.
type commandWindow struct {
	open *sourceledger.OpenCommandWindow
	// unobserved lists the folders a window was due to cover when it could not
	// open; empty when one opened or none was due.
	unobserved       []api.CommandFolderCoverage
	fallbackGitRoots []gitrepo.AttachedRoot
	fallbackOutside  []string
	scratch          scratchListing
}

// scratchListing lists the session's scratch when a command that could fill it
// has ended. A window does not state this: it may not open, and a worker's
// leaves that worker's own scratch out.
type scratchListing struct {
	commands                sourceledger.CommandWindowOpener
	projectID, session, dir string
}

func scratchListingFor(tctx tools.ToolContext) scratchListing {
	return scratchListing{
		commands: tctx.Source.Commands, projectID: tctx.Identity.ProjectID,
		session: tctx.Identity.SessionID, dir: tctx.Host.SessionScratchDir,
	}
}

func (l scratchListing) due() bool {
	return l.commands != nil && l.projectID != "" && l.session != "" && l.dir != ""
}

func (l scratchListing) place(ctx context.Context) {
	if !l.due() {
		return
	}
	if err := l.commands.PlaceScratch(context.WithoutCancel(ctx), l.projectID, l.session, l.dir); err != nil {
		slog.WarnContext(ctx, "scratch folder could not be listed", "session_id", l.session, "err", err)
	}
}

// openCommandWindow opens the window for a primary-tree command, or an
// outside-only window for an isolated worker command that carries outside
// write roots (leaving worker overlay writes to promotion). A failure never
// blocks the command; it runs unobserved.
func openCommandWindow(ctx context.Context, tctx tools.ToolContext, toolName, commandLine string) commandWindow {
	return openCommandWindowWithOutside(ctx, tctx, toolName, commandLine, outsideRootSpecs(tctx))
}

func openCommandWindowWithOutside(ctx context.Context, tctx tools.ToolContext, toolName, commandLine string, outside []sourceledger.OutsideRootSpec) commandWindow {
	outside = outsideSpecsForWorkspace(tctx, outside)
	fallback := commandWindow{
		fallbackGitRoots: attachedGitRoots(tctx),
		fallbackOutside:  outsidePaths(outside),
		scratch:          scratchListingFor(tctx),
	}
	due, outsideOnly := commandWindowDue(tctx, outside)
	if !due {
		return fallback
	}
	opener := tctx.Source.Commands
	var roots []sourceledger.RootSpec
	if !outsideOnly {
		roots = make([]sourceledger.RootSpec, 0, len(tctx.Source.Roots))
		for _, root := range tctx.Source.Roots {
			branch, err := tctx.SourceBranch(root.ID)
			if err != nil {
				fallback.unobserved = unobservedFolders(tctx, outside, false)
				return fallback
			}
			roots = append(roots, sourceledger.RootSpec{ID: root.ID, BranchID: branch, Path: root.Path})
		}
	}
	open, err := opener.OpenCommandWindow(ctx, sourceledger.CommandWindowInput{
		ProjectID: tctx.Identity.ProjectID, Roots: roots, OutsideOnly: outsideOnly, Outside: outside,
		SessionID: tctx.Identity.SessionID, JobID: tctx.Identity.WorkerJobID,
		SessionScratch: tctx.Host.SessionScratchDir,
		Turn:           tctx.Identity.UserTurn, ToolCallID: tctx.Identity.ToolCallID,
		ToolName: toolName, CommandLine: commandLine,
	})
	if err != nil {
		slog.WarnContext(ctx, "command window open", "tool", toolName, "session_id", tctx.Identity.SessionID, "err", err)
		fallback.unobserved = unobservedFolders(tctx, outside, outsideOnly)
		return fallback
	}
	fallback.open = open
	return fallback
}

// outsideRootSpecs are the write roots beyond the project the window
// compares, and the granted shared temp locations it reports as unobserved.
func outsideRootSpecs(tctx tools.ToolContext) []sourceledger.OutsideRootSpec {
	roots, unobserved := tctx.OutsideWriteRoots()
	out := make([]sourceledger.OutsideRootSpec, 0, len(roots)+len(unobserved))
	for _, root := range roots {
		out = append(out, sourceledger.OutsideRootSpec{Path: root.Path, Omit: root.Omit, ExactFile: root.ExactFile, Explicit: root.Explicit})
	}
	for _, path := range unobserved {
		out = append(out, sourceledger.OutsideRootSpec{Path: path, Gap: api.SourceWindowGapSharedTemp})
	}
	return out
}

// unobservedFolders states every folder a window was due to cover as not
// observed: none had its starting state recorded before the command started.
func unobservedFolders(tctx tools.ToolContext, outside []sourceledger.OutsideRootSpec, outsideOnly bool) []api.CommandFolderCoverage {
	out := make([]api.CommandFolderCoverage, 0, len(tctx.Source.Roots)+len(outside))
	if !outsideOnly {
		for _, root := range tctx.Source.Roots {
			out = append(out, api.CommandFolderCoverage{Folder: root.Path, Coverage: api.SourceWindowCoverageNotObserved, Reason: api.SourceWindowGapBaselineIncomplete})
		}
	}
	for _, root := range outside {
		row := api.CommandFolderCoverage{
			Folder:   root.Path,
			Coverage: api.SourceWindowCoverageNotObserved,
			Reason:   api.SourceWindowGapBaselineIncomplete,
		}
		if root.Gap != "" {
			row.Reason = root.Gap
		}
		out = append(out, row)
	}
	return out
}

func coverageFact(coverage []sourceledger.FolderCoverage) []api.CommandFolderCoverage {
	out := make([]api.CommandFolderCoverage, 0, len(coverage))
	for _, folder := range coverage {
		out = append(out, folder.ActivityFact(folder.Folder))
	}
	return out
}

// noteBoundary records the confinement a process of the window ran under; an
// unconfined one could write anywhere beyond the project.
func (w commandWindow) noteBoundary(boundary confine.Boundary) {
	if w.open != nil && !boundary.Applied {
		w.open.MarkUnconfined()
	}
}

// outsideSpecsForWorkspace filters worker outside observation strictly to
// explicit non-gap targets so implicit session scratch and shared-temp gap
// entries never trigger or join a worker outside-only window. Primary-tree
// commands keep their full outside spec list unchanged.
func outsideSpecsForWorkspace(tctx tools.ToolContext, specs []sourceledger.OutsideRootSpec) []sourceledger.OutsideRootSpec {
	if tctx.Source.SourceWorkspaceKind != api.SourceWorkspaceKindWorker {
		return specs
	}
	var filtered []sourceledger.OutsideRootSpec
	for _, spec := range specs {
		if spec.Explicit && spec.Gap == "" {
			filtered = append(filtered, spec)
		}
	}
	return filtered
}

// commandWindowDue reports whether commands in this context are observed and
// whether observation is limited to outside write roots (isolated workers).
func commandWindowDue(tctx tools.ToolContext, outside []sourceledger.OutsideRootSpec) (due bool, outsideOnly bool) {
	if tctx.Source.Commands == nil || tctx.Identity.ProjectID == "" {
		return false, false
	}
	if tctx.Source.SourceWorkspaceKind == api.SourceWorkspaceKindWorker {
		return len(outsideSpecsForWorkspace(tctx, outside)) > 0, true
	}
	if len(tctx.Source.Roots) == 0 {
		return false, false
	}
	if tctx.Source.SourceWorkspaceKind == "" || tctx.Source.SourceWorkspaceKind == api.SourceWorkspaceKindProject {
		return true, false
	}
	return false, false
}

// closeNow ends the window once the process has exited, detached from the
// tool's cancellation so an interrupted call still lands its changes.
func (w commandWindow) closeNow(ctx context.Context) {
	w.scratch.place(ctx)
	if w.open == nil {
		invalidateUnobservedLinkedWriteRoots(w.fallbackGitRoots, w.fallbackOutside)
		return
	}
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commandWindowCloseBudget)
	defer cancel()
	if err := w.open.Close(closeCtx); err != nil {
		slog.WarnContext(ctx, "command window close", "window_id", w.open.ID, "err", err)
		invalidateUnobservedLinkedWriteRoots(w.fallbackGitRoots, w.fallbackOutside)
	}
}

// fact states the window on a command result; nil when none was due.
func (w commandWindow) fact() *hostcmd.SourceWindow {
	if w.open == nil {
		if len(w.unobserved) > 0 {
			return &hostcmd.SourceWindow{Coverage: w.unobserved}
		}
		return nil
	}
	return &hostcmd.SourceWindow{ID: w.open.ID, Settled: w.open.PrepareReceipt(), Coverage: coverageFact(w.open.Coverage())}
}

// closeOnExit ends the window when a promoted or background process exits.
func (w commandWindow) closeOnExit(ctx context.Context, registry *bgprocess.Registry, sessionID, handle string) {
	if w.open == nil && len(w.fallbackOutside) == 0 && !w.scratch.due() {
		return
	}
	if registry == nil {
		w.closeNow(ctx)
		return
	}
	background := context.WithoutCancel(ctx)
	registry.Lifecycle.OnExit(sessionID, handle, func() { w.closeNow(background) })
}

func attachedGitRoots(tctx tools.ToolContext) []gitrepo.AttachedRoot {
	var out []gitrepo.AttachedRoot
	for _, root := range tctx.Source.Roots {
		if root.External || strings.TrimSpace(root.ID) == "" || strings.TrimSpace(root.Path) == "" {
			continue
		}
		out = append(out, gitrepo.AttachedRoot{ID: root.ID, Path: root.Path})
	}
	return out
}

func outsidePaths(specs []sourceledger.OutsideRootSpec) []string {
	out := make([]string, 0, len(specs))
	for _, spec := range specs {
		if p := strings.TrimSpace(spec.Path); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func invalidateUnobservedLinkedWriteRoots(roots []gitrepo.AttachedRoot, outside []string) {
	if len(roots) == 0 || len(outside) == 0 {
		return
	}
	resolver := gitrepo.NewCheckoutResolver(roots)
	if !resolver.HasRepositories() {
		return
	}
	for _, path := range outside {
		if addr, ok := resolver.ResolvePath(path); ok {
			if addr.Rel == "" || addr.Rel == "." {
				sourcecatalog.Process().InvalidateRoot(addr.RootPath)
				continue
			}
			sourcecatalog.Process().InvalidateRoot(addr.RootPath, addr.Rel)
		}
	}
}

// stateChanges states on the call's result that a process of the window changed
// files: now when the window has settled, otherwise through late once it has.
func (w commandWindow) stateChanges(ctx context.Context, tctx tools.ToolContext, late tools.ProgramEffectSink) {
	out := tctx.Effects.Out
	if w.open == nil || out == nil || out.FilesChanged() {
		return
	}
	ctx = context.WithoutCancel(ctx)
	changed := func() bool {
		found, err := w.open.ChangedFiles(ctx)
		if err != nil {
			slog.WarnContext(ctx, "command window changes", "window_id", w.open.ID, "err", err)
		}
		return found
	}
	select {
	case <-w.open.Settled():
		if changed() {
			out.NoteFilesChanged()
		}
		return
	default:
	}
	if late == nil {
		return
	}
	go func() {
		<-w.open.Settled()
		if changed() {
			late.AppendProgramEffects(ctx, tctx.Identity.SessionID, tctx.Identity.ToolCallID, tools.ProgramEffects{FilesChanged: true})
		}
	}()
}

func stateObservation(tctx tools.ToolContext, window *hostcmd.SourceWindow) {
	if fact := observationFact(window); fact != nil {
		tctx.Effects.Out.StateCardFact(*fact)
	}
}

func observationFact(window *hostcmd.SourceWindow) *api.ActionFact {
	if window == nil {
		return nil
	}
	fact := api.ActionFact{Kind: api.ActionFactSourceObservation}
	for _, folder := range window.Coverage {
		if folder.Coverage != api.SourceWindowCoverageComplete {
			fact.SourceCoverage = append(fact.SourceCoverage, folder)
		}
	}
	if window.ID != "" && !window.Settled {
		fact.SourceWindows = []string{window.ID}
	}
	if len(fact.SourceCoverage) == 0 && len(fact.SourceWindows) == 0 {
		return nil
	}
	return &fact
}
