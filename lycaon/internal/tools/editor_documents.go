package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrEditorDocumentMoved reports that the open document's revision advanced
// since the agent's read or a prepared review. Retrying retains the same
// read basis; incompatible edits require another agent read.
var ErrEditorDocumentMoved = errors.New("editor document changed since it was read")

// EditorDocumentMoved carries the current revision observed by a refused
// revision comparison so callers report the actual current revision.
type EditorDocumentMoved struct {
	DocumentID string
	Expected   int64
	Current    int64
}

func (e *EditorDocumentMoved) Error() string {
	return fmt.Sprintf("%s: expected revision %d, found %d", ErrEditorDocumentMoved, e.Expected, e.Current)
}

func (e *EditorDocumentMoved) Unwrap() error { return ErrEditorDocumentMoved }

var ErrEditorReadRequired = errors.New("read the shared document before editing it")

// ErrEditorExecutionConflict reports that a pinned program edit's document or
// published file moved after capture. It is never retried or rebased.
var ErrEditorExecutionConflict = errors.New("editor document changed since the program captured it")

// EditorFileChanged reports an open document whose file changed outside it:
// the base the document sits on and the file now on disk. Saving the document
// would overwrite that change.
type EditorFileChanged struct {
	DocumentID      string
	RootID, Path    string
	BaseSHA256      string
	BaseAbsent      bool
	CurrentRevision int64
	DiskSHA256      string
	DiskAbsent      bool
}

func (e *EditorFileChanged) Error() string {
	return "the file at " + e.Path + " changed outside its open document"
}

func (e *EditorFileChanged) Unwrap() error { return ErrEditorExecutionConflict }

// EditorAgentCall names the agent tool call that causes a document save.
type EditorAgentCall struct {
	SessionID  string
	Turn       int
	ToolCallID string
	ToolName   string
}

// EditorUnsavedDocument identifies a draft left unsaved by a launch.
type EditorUnsavedDocument struct {
	RootID, Path string
	Cause        string
}

type EditorLaunchSave struct {
	Unsaved []EditorUnsavedDocument
}

// EditorDocumentText is what an open editor document presents for one
// project-tree path: the text the person sees, whatever the file holds.
type EditorDocumentText struct {
	ID, FileID, RootID, Path string
	Revision                 int64
	// Text is the LF-normalized draft.
	Text string
	// SHA256 identifies the bytes a save of this draft writes; for a clean
	// document it is the saved file's hash. Only an opened or previewed
	// document has it.
	SHA256 string
	// BaseSHA256 is the published file the document sits on; empty when absent.
	BaseSHA256 string
	// Encoding and EOL are the recorded representation a save writes.
	Encoding, EOL string
	// IsItsFile says the text is the file on disk as saved; otherwise the
	// document's file is what a save would write.
	IsItsFile bool
	// Diverged says the file changed outside in a way the text could not take in.
	Diverged bool
	// Absent says the path has no file on disk; the document holds a draft
	// for it, and a write recreates the file.
	Absent bool
	// ReadSpans restricts a partial read basis to complete delivered lines.
	// ReadWhole distinguishes a complete read from an empty partial scope.
	ReadSpans []documentcore.LineSpan
	ReadWhole bool
}

// CoversLines reports whether every line in the inclusive range was delivered.
func (d EditorDocumentText) CoversLines(startLine, endLine int) bool {
	if d.ReadWhole {
		return true
	}
	if startLine <= 0 || endLine < startLine {
		return false
	}
	for _, s := range d.ReadSpans {
		if s.StartLine <= startLine && endLine <= s.EndLine {
			return true
		}
	}
	return false
}

// EditorDocumentState is accepted metadata; it never materializes draft text.
type EditorDocumentState struct {
	ID, RootID, Path, BaseSHA256 string
	Revision                     int64
	DraftBytes, BaseBytes        int64
	Absent                       bool
}

// EditorDocumentPath addresses one open document in a project tree.
type EditorDocumentPath struct {
	RootID string
	Path   string
	Text   string
}

// EditorDocumentEdit is one agent edit applied through an open document.
// ExpectedRevision is the revision the content was computed against.
type EditorDocumentEdit struct {
	DocumentID       string
	ExpectedRevision int64
	ReviewedRevision int64
	Content          string
	// Encoding makes Content the finished text of the file: it lands in this
	// encoding with its own line endings, and the document takes over both.
	// Empty keeps the document's.
	Encoding    string
	OperationID string
	SessionID   string
	Turn        int
	ToolCallID  string
	ToolName    string
	// Pin admits a program edit only at its captured state: no read basis,
	// anchoring or retry. ExpectedRevision equals Pin.Revision.
	Pin *EditorDocumentPin
}

// EditorDocumentPin is the accepted revision and published base a program
// operation captured before preparing its change.
type EditorDocumentPin struct {
	Revision   int64
	BaseSHA256 string
	Absent     bool
}

// EditorDocumentApplied reports where an accepted agent edit landed: Saved
// says the file holds it, PublicationError says why a publication failed.
type EditorDocumentApplied struct {
	PublicationError error
	Document         EditorDocumentText
	Saved            bool
	// HeldVersionID addresses the retained state holding an unsaved edit.
	HeldVersionID string
	// Replayed reports that the edit matched an existing durable receipt.
	Replayed bool
	// CommittedRevision is the revision originally produced by this operation.
	CommittedRevision int64
	// CommittedSHA256 identifies the file saved by this operation when known.
	CommittedSHA256 string
}

// EditorDocumentPreview describes the exact rebased text awaiting acceptance.
type EditorDocumentPreview struct {
	Before                  EditorDocumentText
	After, AfterSHA256      string
	BeforeBytes, AfterBytes int64
	// Accepted reports that the document already holds this operation's edit.
	Accepted bool
}

// EditorDraftFile is a document with the file a save of it writes. Content is
// the text of Bytes, line endings included.
type EditorDraftFile struct {
	Document EditorDocumentText
	Content  string
	Bytes    []byte
}

type EditorDocumentPublicationCandidate struct {
	DraftBytes, BaseBytes int64
	Load                  func(context.Context) (EditorDocumentPublication, error)
}

type EditorDocumentPublication struct {
	BaseBytes    int64
	RootID, Path string
	Document     EditorDocumentText
	Publish      func(context.Context) (EditorDocumentText, error)
}

type EditorDocuments interface {
	FreezeAgentReads(projectID, sessionID string) map[string]documentcore.ReadBasis
	RememberAgentRead(projectID, sessionID string, document EditorDocumentText)
	RememberAgentReadSpans(projectID, sessionID string, document EditorDocumentText, spans []documentcore.LineSpan)
	RememberAgentReadBytes(projectID, sessionID string, document EditorDocumentText, source documentcore.ReadSource, start, end int64)
	// AdvanceAgentRead moves the basis to a result that is exactly the proposed
	// text, in the chat's cache and this response's frozen set, and withdraws
	// it for any other result.
	AdvanceAgentRead(projectID, sessionID string, frozen *AgentReadBases, edit EditorDocumentEdit, document EditorDocumentText)
	AgentReadBase(ctx context.Context, projectID, sessionID, documentID string, frozen *AgentReadBases) (EditorDocumentText, error)
	PreviewAgentEdits(ctx context.Context, projectID string, edits []EditorDocumentEdit) ([]EditorDocumentPreview, error)
	// OpenDocument opens existing supported text, including files without a UI tab.
	// Missing and unsupported files return ok false.
	OpenDocument(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (doc EditorDocumentText, ok bool, err error)
	// DraftFile returns a document with the file a save of it writes, read
	// together. Revision zero is the present one; any other is retained, and
	// returns ErrEditorDocumentMoved once it is gone.
	DraftFile(ctx context.Context, projectID, documentID string, revision int64) (EditorDraftFile, error)
	// VisitUnsavedDocuments streams accepted metadata for an exact path or subtree.
	// Empty path selects the root; no document is opened or reconciled.
	VisitUnsavedDocuments(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string, descendants bool, visit func(EditorDocumentState) error) error
	// DocumentRevisions returns the present revision of each of the project's
	// documents by its ID.
	DocumentRevisions(ctx context.Context, projectID string) (map[string]int64, error)
	// FirstTextSince returns the first revision after since in which a person or
	// another tool call wrote in the document.
	FirstTextSince(ctx context.Context, projectID, documentID string, since int64, toolCallID string) (revision int64, written bool, err error)
	// RetainRevision keeps a document revision so a program edit prepared
	// against it anchors there after later typing. A revision already passed
	// and not retained returns ErrEditorDocumentMoved.
	RetainRevision(ctx context.Context, projectID, documentID string, revision int64) error
	// SaveForAgentOperation saves each unsaved document at path, or beneath it
	// with descendants, before an agent operation acts on the file there. A
	// document whose file changed outside it returns *EditorFileChanged.
	SaveForAgentOperation(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string, descendants bool, call EditorAgentCall) error
	// SaveForAgentLaunch publishes person-authored drafts before process start.
	SaveForAgentLaunch(ctx context.Context, projectID string, branch sourcebranch.ID, call EditorAgentCall, pinned func(documentID string, revision int64) bool) (EditorLaunchSave, error)
	// DirtyDocuments lists the project's documents whose draft differs from
	// the saved file, so a search reads the person's text instead.
	DirtyDocuments(ctx context.Context, projectID string, branch sourcebranch.ID) ([]EditorDocumentPath, error)
	// VisitAgentPublications offers accepted drafts; the host admits each save.
	VisitAgentPublications(ctx context.Context, projectID string, branch sourcebranch.ID, sessionID string, turn int, toolCallID string, visit func(EditorDocumentPublicationCandidate) error) error
	// ApplyAgentEdit anchors changes in ExpectedRevision and publishes them.
	// Overlapping changes return ErrEditorDocumentMoved without changing the
	// read basis; a failed publication of an accepted edit is a result.
	ApplyAgentEdit(ctx context.Context, projectID string, edit EditorDocumentEdit) (EditorDocumentApplied, error)
}

// ProjectDocuments returns the shared document view for this project's own tree.
// A worker on a private branch reads its separate copy.
func ProjectDocuments(tc ToolContext) (EditorDocuments, bool) {
	if tc.Source.EditorDocuments == nil || strings.TrimSpace(tc.Identity.ProjectID) == "" {
		return nil, false
	}
	if tc.Source.SourceWorkspaceKind != api.SourceWorkspaceKindProject || strings.TrimSpace(tc.Source.WorkerBranchRoot) != "" {
		return nil, false
	}
	return tc.Source.EditorDocuments, true
}
