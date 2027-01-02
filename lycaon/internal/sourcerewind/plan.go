// Package sourcerewind restores a selected source-history suffix through the
// shared mutation journal, retaining exact provenance and recovery state.
package sourcerewind

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type Documents interface {
	RecoverSourceRewind(context.Context, *project.Project, []sourceledger.RewindFile, func() error) error
	RollbackSourceRewind(context.Context, *project.Project, []sourceledger.RewindFile, func() error) error
	ResolveSourceRewind(context.Context, *project.Project, string, []string, *sourceledger.RewindPlan) error
	CheckSourceRewind(context.Context, *project.Project, []sourceledger.RewindFile) ([]sourceledger.RewindIssue, error)
	WithSourceRewind(context.Context, *project.Project, []sourceledger.RewindFile, func() error) error
}

type Planner interface {
	PlanRewind(context.Context, string, string, []string) (sourceledger.RewindPlan, error)
}

type Service struct {
	Planner   Planner
	Mutations sourceeffect.Journal
	Documents Documents
}

// Phase is where one rewind operation stands.
type Phase string

const (
	PhasePrepared     Phase = "prepared"
	PhaseApplying     Phase = "applying"
	PhaseFilesApplied Phase = "files_applied"
	PhaseRollingBack  Phase = "rolling_back"
	PhaseRolledBack   Phase = "rolled_back"
)

// Operation is persisted by the session transaction before the first file
// effect. Contents remain available for recovery even if blob retention runs.
type Operation struct {
	AttemptID   string `json:"attempt_id"`
	ProjectID   string `json:"project_id"`
	WorkspaceID string `json:"workspace_id"`
	PersonID    string `json:"person_id"`
	Files       []File `json:"files"`
	Applied     int    `json:"applied"`
	Pending     bool   `json:"pending"`
	StepAttempt int    `json:"step_attempt,omitempty"`
	Phase       Phase  `json:"phase"`
	// Settled files already hold their target, so no step touches them.
	Settled []File `json:"-"`
}

type File struct {
	sourceledger.RewindFile
	RootPath     string
	AllowedRoots []string
	Mode         uint32
	Folders      []Folder `json:",omitempty"`
}

func (s *Service) Prepare(ctx context.Context, p *project.Project, sessionID string, anchors []string) (*Operation, error) {
	if s == nil || s.Planner == nil || s.Mutations == nil {
		return nil, fmt.Errorf("source rewind service unavailable")
	}
	plan, err := s.Planner.PlanRewind(ctx, p.ID, sessionID, anchors)
	if err != nil {
		return nil, err
	}
	if s.Documents != nil {
		if err := s.Documents.ResolveSourceRewind(ctx, p, sessionID, anchors, &plan); err != nil {
			return nil, err
		}
	}
	op := &Operation{AttemptID: uuid.NewString(), ProjectID: p.ID, WorkspaceID: p.WorkspaceID(), Phase: PhasePrepared, Files: []File{}}
	for _, file := range plan.Files {
		if file.Target.State == api.SourceVersionStateAbsent {
			file.Target.Path = file.Expected.Path
			file.Target.RootID = file.Expected.RootID
		}
		if file.Expected.State == api.SourceVersionStateAbsent {
			file.Expected.Path = file.Target.Path
			file.Expected.RootID = file.Target.RootID
		}
		issue := func(code string) {
			plan.Issues = append(plan.Issues, sourceledger.RewindIssue{RootID: file.Expected.RootID, Path: file.Expected.Path, Code: code})
		}
		root := ""
		for _, r := range p.Roots {
			if r.ID == file.Expected.RootID {
				root = r.Path
				break
			}
		}
		if root == "" || file.Expected.RootID != file.Target.RootID || p.BranchForRoot(file.Expected.RootID) != file.BranchID {
			issue("workspace_unavailable")
			continue
		}
		f := File{RewindFile: file, RootPath: root, Mode: 0o644}
		for _, attached := range p.Roots {
			f.AllowedRoots = append(f.AllowedRoots, attached.Path)
		}
		invalidLink := false
		for _, state := range []sourceledger.RestorableVersion{file.Expected, file.Target} {
			if state.State != api.SourceVersionStateLink {
				continue
			}
			if err := projectpaths.AdmitLinkTargetRoots(filepath.Join(root, filepath.FromSlash(state.Path)), string(state.Content), f.AllowedRoots); err != nil {
				issue("link_target_outside_workspace")
				invalidLink = true
				break
			}
		}
		if invalidLink {
			continue
		}
		// Someone may already have put the file back, or moved it out of the way.
		if file.Expected.Path == file.Target.Path && f.check(file.Target) == nil {
			op.Settled = append(op.Settled, f)
			continue
		}
		if err := f.check(file.Expected); err != nil && !f.replacesFolder() {
			code := "working_file_changed"
			if file.Expected.State == api.SourceVersionStateAbsent {
				code = "destination_occupied"
			}
			issue(pathIssue(err, code))
			continue
		}
		if file.Expected.State == api.SourceVersionStateContent {
			info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(file.Expected.Path)))
			if err != nil {
				return nil, err
			}
			f.Mode = uint32(info.Mode().Perm())
		}
		if sameState(file.Expected, file.Target) {
			continue
		}
		if err := f.step(false).require(fseffect.StepUntouched); err != nil && !f.replacesFolder() {
			issue(pathIssue(err, "destination_occupied"))
			continue
		}
		op.Files = append(op.Files, f)
	}
	occupied, err := op.arrangeFolders()
	if err != nil {
		return nil, err
	}
	plan.Issues = append(plan.Issues, occupied...)
	if len(plan.Issues) > 0 {
		return nil, &sourceledger.RewindBlockedError{Issues: plan.Issues}
	}
	return op, nil
}

// pathIssue names why a path is not in the state a rewind needs.
func pathIssue(err error, otherwise string) string {
	var unread *fspath.UnreadError
	if errors.As(err, &unread) {
		return "file_unreadable"
	}
	return otherwise
}

func (o *Operation) Paths() []string {
	paths := []string{}
	seen := map[string]bool{}
	for _, f := range o.Files {
		for _, p := range []string{f.Expected.Path, f.Target.Path} {
			if !seen[p] {
				paths = append(paths, p)
				seen[p] = true
			}
		}
	}
	return paths
}

func (o *Operation) Selection() []sourceledger.RewindFile {
	files := make([]sourceledger.RewindFile, 0, len(o.Files))
	for _, f := range o.Files {
		selection := f.RewindFile
		selection.ActorPersonID = o.PersonID
		files = append(files, selection)
	}
	return files
}

func sameState(a, b sourceledger.RestorableVersion) bool {
	return a.State == b.State && a.SHA256 == b.SHA256 && a.Path == b.Path && a.RootID == b.RootID
}

// Recovery resolves the same logical roots and branch before touching disk.
func (o *Operation) ValidateWorkspace(p *project.Project) error {
	if p == nil || p.ID != o.ProjectID || p.WorkspaceID() != o.WorkspaceID || o.Applied < 0 || o.Applied > len(o.Files) {
		return fmt.Errorf("invalid rewind recovery identity")
	}
	if _, err := uuid.Parse(o.AttemptID); err != nil {
		return fmt.Errorf("invalid rewind recovery attempt")
	}
	if o.StepAttempt < 0 {
		return fmt.Errorf("invalid rewind recovery step attempt")
	}
	switch o.Phase {
	case PhasePrepared, PhaseRolledBack:
		if o.Applied != 0 || o.Pending || o.StepAttempt != 0 {
			return fmt.Errorf("invalid rewind preparation cursor")
		}
	case PhaseFilesApplied:
		if o.Applied != len(o.Files) || o.Pending || o.StepAttempt != 0 {
			return fmt.Errorf("invalid rewind completion cursor")
		}
	case PhaseApplying, PhaseRollingBack:
		if o.Pending && o.Applied == len(o.Files) {
			return fmt.Errorf("invalid pending rewind cursor")
		}
	default:
		return fmt.Errorf("unknown rewind phase %q", o.Phase)
	}
	for _, file := range o.Files {
		if err := file.validate(); err != nil {
			return err
		}
		found := false
		for _, root := range p.Roots {
			if root.ID == file.Expected.RootID && filepath.Clean(root.Path) == filepath.Clean(file.RootPath) && p.BranchForRoot(root.ID) == file.BranchID {
				found = true
				break
			}
		}
		if !found {
			return &sourceledger.RewindBlockedError{Issues: []sourceledger.RewindIssue{{RootID: file.Expected.RootID, Path: file.Expected.Path, Code: "workspace_unavailable"}}}
		}
	}
	return nil
}

func (f File) validate() error {
	if f.FileID == "" || f.Expected.RootID != f.Target.RootID || f.Mode > 0o777 {
		return fmt.Errorf("invalid rewind file identity")
	}
	for _, v := range []sourceledger.RestorableVersion{f.Expected, f.Target} {
		if _, err := location(f.RootPath, v.Path); err != nil {
			return err
		}
		switch v.State {
		case api.SourceVersionStateContent, api.SourceVersionStateLink:
			if textfile.SHA256(v.Content) != v.SHA256 {
				return fmt.Errorf("rewind content integrity mismatch")
			}
			if v.State == api.SourceVersionStateLink && (len(v.Content) == 0 || bytes.IndexByte(v.Content, 0) >= 0) {
				return fmt.Errorf("invalid retained symbolic link target")
			}
		case api.SourceVersionStateAbsent:
			if len(v.Content) != 0 || v.SHA256 != "" {
				return fmt.Errorf("invalid absent rewind state")
			}
		default:
			return fmt.Errorf("unsupported rewind state %q", v.State)
		}
	}
	for _, folder := range f.Folders {
		if _, err := location(f.RootPath, folder.Path); err != nil {
			return err
		}
		if folder.Path != f.Target.Path && !below(f.Target.Path, folder.Path) || folder.Mode > 0o777 {
			return fmt.Errorf("invalid rewind folder")
		}
	}
	return nil
}
