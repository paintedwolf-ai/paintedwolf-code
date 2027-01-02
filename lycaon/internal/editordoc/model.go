// Package editordoc manages editor drafts and filesystem saves.
package editordoc

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/pkg/api"
)

var (
	ErrReadOnly         = errors.New("editor source is read-only")
	ErrNotFound         = errors.New("editor document not found")
	ErrInvalidEOL       = errors.New("editor line ending must be lf or crlf")
	ErrRevisionConflict = errors.New("editor document revision conflict")
	ErrRootDetached     = errors.New("editor document root is not attached")
	// ErrOperationConflict rejects operation reuse with different input.
	ErrOperationConflict = errors.New("editor save operation id was already used for different input")
	errPlaceTaken        = errors.New("editor document path already has a document")
	// errDocumentRemoved joins the refusal of a write whose document ended
	// after it was read, as when another file moves to its path.
	errDocumentRemoved = errors.New("editor document was removed")
)

// RevisionConflict reports a refused revision check together with the current
// revision observed at refusal time.
type RevisionConflict struct {
	DocumentID string
	Expected   int64
	Current    int64
}

func (e *RevisionConflict) Error() string {
	return fmt.Sprintf("%s: document %s expected revision %d, found %d", ErrRevisionConflict, e.DocumentID, e.Expected, e.Current)
}

func (e *RevisionConflict) Unwrap() error { return ErrRevisionConflict }

type Document struct {
	ID, ProjectID, FileID, RootID, Path string
	WorkspaceID                         string
	BranchID                            sourcebranch.ID
	Draft                               string
	Revision                            int64
	Dirty                               bool
	// HeldAgentVersionID retains an unsaved agent edit until a save settles it.
	HeldAgentVersionID string
	DocumentBase
}

// DocumentBase holds baseline file content and encoding attributes.
type DocumentBase struct {
	OutsideParentBinding string `json:"-"`

	BaseContent, BaseSHA256, Encoding string
	SizeBytes                         int64
	EOL, BaseEOL                      string
	MixedEOL, BaseMixedEOL            bool
	CreatedAt                         time.Time
	DocumentState
}

// DocumentState holds synchronization, epoch, and CRDT state.
type DocumentState struct {
	UpdatedAt time.Time
	Diverged  bool
	// Absent says the path has no file on disk; the draft and saved base stay.
	Absent              bool
	CheckoutUnavailable bool `json:"-"`
	Epoch               int64
	PublishedRevision   int64
	SaveRevision        int64  `json:"-"`
	SaveRemainder       string `json:"save_remainder,omitempty"`
	StateVector         []byte
	CRDTUpdate          []byte
	ReplicaID           uint32
	DocumentReplica
}

// DocumentReplica holds participant, history, and checkpoint state.
type DocumentReplica struct {
	Participants        []Participant
	CommandHistory      *CommandHistory
	historyVector       []byte
	authorship          authorshipContext
	pinnedCheckpoint    []byte
	publishedCheckpoint []byte
	filesystemClient    uint32
	plannedEdits        []documentcore.Edit
	replicaCommit       *replicaCommit
}

// HoldsDraft reports whether the document has typed text or an agent edit that
// waits for a save. The file may hold the same text.
func (d *Document) HoldsDraft() bool { return d.Dirty || d.HeldAgentVersionID != "" }

// holdsUnsavedText reports whether no file holds the document's text. In SQL it
// is db.UnsavedEditorText.
func (d *Document) holdsUnsavedText() bool { return d.Dirty || d.Absent && d.HoldsDraft() }

// IsItsFile reports whether the document's text is the file on disk as saved.
func (d *Document) IsItsFile() bool { return !d.Dirty && !d.Diverged && !d.Absent }

// MutationStatus is the journal state of one editor_mutations row.
type MutationStatus string

const (
	MutationPrepared    MutationStatus = "prepared"
	MutationFileApplied MutationStatus = "file_applied"
	MutationComplete    MutationStatus = "complete"
	MutationConflict    MutationStatus = "conflict"
	MutationFailed      MutationStatus = "failed"
)

// Mutation journals a save with explicit user or agent attribution.
type Mutation struct {
	ClientID                                                    string
	ReplayCompacted                                             bool
	BranchID                                                    sourcebranch.ID
	BeforeCheckpoint                                            []byte
	Checkpoint                                                  []byte
	ID, DocumentID, ProjectID, FileID, RootID, Path             string
	InputDigest, ExpectedSHA256, AfterSHA256, Encoding, Content string
	BeforeBytes, AfterBytes                                     []byte
	Status                                                      MutationStatus
	SessionID, Error, ResponseJSON                              string
	Turn                                                        int
	CreatedAt, UpdatedAt                                        time.Time
	DraftRevision                                               int64
	EOL                                                         string
	Origin                                                      api.SourceChangeOrigin
	// PersonID is the person who saved; agent saves have none.
	PersonID             string
	ToolCallID, ToolName string
	Remainder            string
}

type saveActor struct {
	Origin     api.SourceChangeOrigin
	PersonID   string
	ClientID   string
	SessionID  string
	Turn       int
	ToolCallID string
	ToolName   string
}

func saveInputDigest(documentID, projectID string, actor saveActor, expected int64) string {
	turn := actor.Turn
	// User affiliation is captured at admission; a retry may arrive in a later turn.
	if actor.Origin == api.SourceChangeOriginUser {
		turn = 0
	}
	raw := strings.Join([]string{
		documentID, projectID, string(actor.Origin), actor.PersonID, actor.ClientID, actor.SessionID,
		actor.ToolCallID, actor.ToolName,
		strconv.Itoa(turn), strconv.FormatInt(expected, 10),
	}, "\x00")
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func rootPath(p *project.Project, rootID string) string {
	if rootID != "" && rootID == p.Outside.ID {
		return projectroot.OutsidePath
	}
	for _, root := range p.Roots {
		if root.ID == rootID {
			return fspath.CanonicalPath(root.Path)
		}
	}
	return ""
}

func normalizeEOL(content string) (string, string, bool) {
	crlf := strings.Count(content, "\r\n")
	withoutCRLF := strings.ReplaceAll(content, "\r\n", "")
	lf := strings.Count(withoutCRLF, "\n")
	eol := "lf"
	if crlf > 0 && lf == 0 {
		eol = "crlf"
	}
	return strings.ReplaceAll(content, "\r\n", "\n"), eol, crlf > 0 && lf > 0
}

// Expose the outside namespace only for outside documents.
func documentProject(p *project.Project, rootID string) *project.Project {
	if p != nil && rootID != "" && rootID == p.Outside.ID {
		return project.WithOutside(p)
	}
	return p
}
