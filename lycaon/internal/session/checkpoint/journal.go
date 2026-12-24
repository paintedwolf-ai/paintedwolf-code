package checkpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourcerewind"
)

const (
	rewindJournalVersion = 3
	rewindDirName        = "rewinds"
	rewindJournalName    = "journal.json"

	// Version 2 repeated the phase of its source operation beside it.
	rewindJournalVersionTwoPhases = 2
)

// Journal is the record of a rewind's file changes. The phase of its source operation alone says
// whether an interrupted rewind goes forward or back.
type Journal struct {
	Version         int                     `json:"version"`
	ID              string                  `json:"id"`
	SessionID       string                  `json:"checkpoint_session_id"`
	TranscriptID    string                  `json:"transcript_session_id"`
	AnchorMessageID string                  `json:"anchor_message_id"`
	ProjectDir      string                  `json:"project_dir"`
	Source          *sourcerewind.Operation `json:"source"`
	path            string
	sourceApply     func() error
	sourceRollback  func() error
}

func LoadJournal(path string) (*Journal, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var stored struct {
		Journal
		RepeatedPhase *string `json:"phase"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&stored); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("rewind journal has trailing data")
	}
	journal := stored.Journal
	if journal.Version == rewindJournalVersionTwoPhases && stored.RepeatedPhase != nil {
		journal.Version, stored.RepeatedPhase = rewindJournalVersion, nil
	}
	if journal.Version != rewindJournalVersion || stored.RepeatedPhase != nil || strings.TrimSpace(journal.ID) == "" || journal.Source == nil {
		return nil, fmt.Errorf("unsupported rewind journal")
	}
	journal.path = filepath.Clean(path)
	return &journal, nil
}

func (j *Journal) Write() error {
	if j == nil || strings.TrimSpace(j.path) == "" {
		return fmt.Errorf("rewind journal path is empty")
	}
	raw, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(j.path),
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
}

func (j *Journal) Apply() ([]string, error) {
	if j.Source == nil || j.sourceApply == nil {
		return nil, fmt.Errorf("source rewind journal unavailable")
	}
	err := j.sourceApply()
	return j.Source.Paths(), err
}
func (j *Journal) Rollback() error {
	if j.Source == nil || j.sourceRollback == nil {
		return fmt.Errorf("source rewind journal unavailable")
	}
	return j.sourceRollback()
}

// GoesForward reports that every file change is written, so only the commit is left.
func (j *Journal) GoesForward() bool { return j.Source.Phase == sourcerewind.PhaseFilesApplied }

// DropRewind removes the journal of one finished rewind. It does not need to read it.
func (s *Store) DropRewind(operationID string) error {
	rel, err := JournalRelPath(s.projectDir, operationID)
	if err != nil {
		return err
	}
	return bloblifecycle.RemoveTree(s.stateRoot, filepath.Dir(filepath.Join(s.stateRoot, rel)))
}

func (j *Journal) Path() string { return j.path }

func NewJournal(cp *Store, man *Manifest, id, sessionID string, source *sourcerewind.Operation) (*Journal, error) {
	rel, err := JournalRelPath(cp.projectDir, id)
	if err != nil {
		return nil, err
	}
	j := &Journal{Version: rewindJournalVersion, ID: id, SessionID: man.SessionID, TranscriptID: sessionID,
		AnchorMessageID: man.AnchorMessageID, ProjectDir: cp.projectDir, Source: source,
		path: filepath.Join(cp.stateRoot, rel)}
	if err := os.MkdirAll(filepath.Dir(j.path), checkpointDirPerm); err != nil {
		return nil, err
	}
	return j, nil
}

func (j *Journal) Bind(ctx context.Context, service *sourcerewind.Service, p *project.Project) error {
	if err := j.Source.ValidateWorkspace(p); err != nil {
		return err
	}
	j.sourceApply = func() error { return service.Apply(ctx, p, j.Source, j.Write) }
	j.sourceRollback = func() error { return service.RollbackProject(ctx, p, j.Source, j.Write) }
	return nil
}
