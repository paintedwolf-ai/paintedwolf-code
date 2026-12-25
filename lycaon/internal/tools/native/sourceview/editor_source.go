package sourceview

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// The receipt note for text served from an unsaved document.
const EditorDraftNote = "served the shared editor document; its unsaved text has not been published as a file version"

// Text retains the origin needed to write back to the served document.
type Text struct {
	Content string
	// disk is the file's own document; nil when the editor served the text.
	Disk *textfile.UntrustedDocument
	// editor is the open document; nil when the file served the text.
	Editor *tools.EditorDocumentText
	Stat   FileStatFacts
}

// SHA256 identifies the served bytes.
func (s Text) SHA256() string {
	if s.Editor != nil {
		return s.Editor.SHA256
	}
	if s.Disk != nil {
		return s.Disk.RawSHA256()
	}
	return ""
}

// DocumentAddress is where a resolved path's editor document lives.
type DocumentAddress struct {
	RootID, Path string
	// Outside marks the project's outside namespace, whose paths display as host paths.
	Outside bool
}

// DisplayPath is how a document at path in this address reads in results.
func (a DocumentAddress) DisplayPath(path string) string {
	if a.Outside {
		return projectroot.OutsideAbs(path)
	}
	return path
}

// DocumentsFor narrows ProjectDocuments to one resolved path. A granted path
// outside the roots has its document in the outside namespace; scratch, tool
// output and host data have none.
func DocumentsFor(tctx tools.ToolContext, resolved projectpaths.Resolved) (tools.EditorDocuments, DocumentAddress, bool) {
	address := DocumentAddress{RootID: strings.TrimSpace(resolved.Root.ID), Path: resolved.ScopeRel}
	if resolved.External {
		if resolved.ToolOutput || resolved.Compressed {
			return nil, DocumentAddress{}, false
		}
		root, rel, ok := tctx.RecordedLocation(resolved.Abs)
		if !ok || !root.Outside {
			return nil, DocumentAddress{}, false
		}
		address = DocumentAddress{RootID: root.ID, Path: rel, Outside: true}
	}
	if address.RootID == "" {
		return nil, DocumentAddress{}, false
	}
	documents, ok := tools.ProjectDocuments(tctx)
	return documents, address, ok
}

// LoadText serves the accepted document when one exists; a failed lookup
// cannot authorize a filesystem write that would bypass an unknown draft.
// The document is held to the file's access budget.
func LoadText(ctx context.Context, tool string, access Access, tctx tools.ToolContext, resolved projectpaths.Resolved) (Text, error) {
	return loadText(ctx, tool, access, tctx, resolved, OpenDocument)
}

// LoadPinnedDestination captures the editor revision before a launch can save it.
func LoadPinnedDestination(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved) (Text, error) {
	return loadText(ctx, "write", AccessMutate, tctx, resolved, OpenPinnedDocument)
}

func loadText(ctx context.Context, tool string, access Access, tctx tools.ToolContext, resolved projectpaths.Resolved, openDocument func(context.Context, tools.ToolContext, projectpaths.Resolved) (tools.EditorDocumentText, bool, error)) (Text, error) {
	doc, open, err := openDocument(ctx, tctx, resolved)
	if err != nil {
		return Text{}, err
	}
	if open {
		// Unsaved text is read without opening the file it belongs to.
		if access != AccessMutate {
			if err := tctx.ReviewFileReads(ctx, resolved.Abs); err != nil {
				return Text{}, err
			}
		}
		if size := int64(len(doc.Text)); size > access.MaxBytes() {
			return Text{}, access.SizeReject(tool, resolved.DisplayPath, size, access.MaxBytes())
		}
		st := Text{Content: doc.Text, Editor: &doc, Stat: FileStatFacts{Size: int64(len(doc.Text))}}
		if access == AccessRead {
			observeWorkerSourceRead(ctx, tctx, resolved, st)
			RecordOutsideRead(ctx, tctx, resolved, st.SHA256(), st.Stat.Size)
		}
		return st, nil
	}
	disk, stat, err := ReadTextDocument(ctx, tool, access, tctx, resolved)
	if err != nil {
		return Text{}, err
	}
	st := Text{Content: disk.Text(), Disk: &disk, Stat: stat}
	if access == AccessRead {
		observeWorkerSourceRead(ctx, tctx, resolved, st)
		RecordOutsideRead(ctx, tctx, resolved, st.SHA256(), st.Stat.Size)
	}
	return st, nil
}

// RecordOutsideRead places a read file in the chat's locations.
func RecordOutsideRead(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, sha256 string, size int64) {
	if resolved.ToolOutput || resolved.Compressed || tctx.Identity.ProjectID == "" || tctx.Identity.SessionID == "" {
		return
	}
	root, rel, ok := tctx.RecordedLocation(resolved.Abs)
	if !ok || !root.Outside {
		return
	}
	recorder := tctx.Source.OutsideReads
	if recorder == nil {
		return
	}
	if _, err := recorder.TrackChatFile(ctx, sourceledger.TrackInput{
		ProjectID: tctx.Identity.ProjectID, RootID: root.ID, Path: rel, SHA256: sha256, Size: size,
	}, tctx.Identity.SessionID, sourceledger.ChatFileRead); err != nil {
		slog.DebugContext(ctx, "Outside read was not recorded", "path", resolved.DisplayPath, "error", err)
		return
	}
	if err := sourcefeed.EmitProjectSignal(ctx, tctx.Identity.ProjectID, tctx.Source.Roots); err != nil {
		slog.DebugContext(ctx, "Outside read event was not published", "project", tctx.Identity.ProjectID, "error", err)
	}
}

func observeWorkerSourceRead(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, st Text) {
	if resolved.External || resolved.ToolOutput {
		return
	}
	coord, ok := tctx.Source.WorkerCoord.(tools.WorkerObservationCoordinator)
	if !ok || coord == nil {
		return
	}
	rootID := strings.TrimSpace(resolved.Root.ID)
	rel := strings.TrimSpace(resolved.ScopeRel)
	if root, locRel, located := tctx.SourceLocation(resolved.Abs); located {
		rootID = root.ID
		rel = locRel
	}
	if rootID == "" || rootID == projectroot.WorkerBranchRootID {
		rootID = "primary"
	}
	if rel == "" {
		rel = resolved.DisplayPath
	}
	sha := st.SHA256()
	size := st.Stat.Size
	if size == 0 && len(st.Content) > 0 {
		size = int64(len(st.Content))
	}
	coord.ObserveWorkerRead(ctx, tctx, tools.WorkerFileObservationFacts{
		RootID: rootID, RelPath: rel, AbsPath: resolved.Abs,
		SHA256: sha, Size: size, ModTimeNS: st.Stat.ModTimeNS,
		Ino: st.Stat.Ino, Dev: st.Stat.Dev, Complete: sha != "",
	})
}

// The receipt note for a draft whose file no longer exists on disk.
const EditorAbsentNote = "served the shared editor document; the file was deleted on disk and only this unsaved draft remains, so a write recreates it"

// DraftOverlay maps absolute paths to the unsaved text the person has
// open for them, so a search over the tree reads what they see.
type DraftOverlay map[string]string

// DraftsFor loads the project's unsaved documents for one invocation.
// Empty when the invocation is not reading the project tree.
func DraftsFor(ctx context.Context, tctx tools.ToolContext) DraftOverlay {
	documents, ok := tools.ProjectDocuments(tctx)
	if !ok {
		return nil
	}
	dirty, err := documents.DirtyDocuments(ctx, tctx.Identity.ProjectID, tctx.Source.ProjectSourceBranch)
	if err != nil {
		slog.WarnContext(ctx, "editor documents unavailable for search; searching files", "err", err)
		return nil
	}
	if len(dirty) == 0 {
		return nil
	}
	overlay := make(DraftOverlay, len(dirty))
	for _, d := range dirty {
		abs, root, err := projectroot.ResolveAbs(tctx.Source.Roots, d.RootID, d.Path)
		if err != nil || root.ID != d.RootID {
			continue
		}
		overlay[abs] = d.Text
	}
	return overlay
}

// lookup returns the unsaved text for an absolute path when the person has it open.
func (o DraftOverlay) Lookup(abs string) ([]byte, bool) {
	if len(o) == 0 {
		return nil, false
	}
	text, ok := o[abs]
	if !ok {
		return nil, false
	}
	return []byte(text), true
}
