package projectsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/textfile"
)

// ErrSourcePermissionChange reports a host refusal to change file mode.
var ErrSourcePermissionChange = errors.New("source permission change failed")

// sourceModeChange is one transition of a file's permission bits.
type sourceModeChange struct {
	From os.FileMode `json:"from"`
	To   os.FileMode `json:"to"`
}

// SourceMakeEditableRequest identifies bytes approved for a mode change.
type SourceMakeEditableRequest struct {
	RootID     string
	Path       string
	BaseSHA256 string
	SessionID  string
	Turn       int
}

// SourceMakeEditableResult reports the applied permission transition.
type SourceMakeEditableResult struct {
	RootID       string
	Path         string
	PreviousMode uint32
	Mode         uint32
	Writable     bool
}

// MakeEditable adds owner-write permission to verified source bytes as one
// recorded change that history can undo.
func (s *SourceMutationService) MakeEditable(ctx context.Context, p ProjectSource, req SourceMakeEditableRequest) (*SourceMakeEditableResult, error) {
	if p == nil || len(p.SourceRoots()) == 0 {
		return nil, ErrSourceNoRoot
	}
	memory, err := newSourceOperationMemory()
	if err != nil {
		return nil, err
	}
	digest, err := sourceMutationDigest(req)
	if err != nil {
		return nil, err
	}
	response, err := s.execute(ctx, uuid.NewString(), p.SourceID(), digest, memory, func() (*sourceMutationPlan, error) {
		return planMakeEditable(p, req)
	})
	if err != nil {
		return nil, err
	}
	var result SourceMakeEditableResult
	if err := json.Unmarshal(response, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func planMakeEditable(p ProjectSource, req SourceMakeEditableRequest) (*sourceMutationPlan, error) {
	baseSHA := strings.ToLower(strings.TrimSpace(req.BaseSHA256))
	if strings.TrimSpace(req.Path) == "" || baseSHA == "" {
		return nil, ErrSourcePathInvalid
	}
	root, rel, err := locateRegularSource(p, req.RootID, strings.TrimSpace(req.Path))
	if err != nil {
		return nil, err
	}
	plan := &sourceMutationPlan{
		sourceMutationAttribution: sourceMutationAttribution{ProjectID: p.SourceID(), WorkspaceID: p.WorkspaceID(), SessionID: req.SessionID, Turn: req.Turn},
		Kind:                      sourcePlanMode,
		RootID:                    root.ID,
		RootPath:                  root.Path,
		Path:                      rel,
		AbsPath:                   filepath.Join(root.Path, filepath.FromSlash(rel)),
		Mode:                      &sourceModeChange{},
	}
	if err := readModeTarget(plan); err != nil {
		return nil, err
	}
	if plan.BaseSHA256 != baseSHA {
		return nil, ErrSourceWriteConflict
	}
	mode, err := sourceFileMode(plan.AbsPath)
	if err != nil {
		return nil, err
	}
	*plan.Mode = sourceModeChange{From: mode, To: mode | 0o200}
	plan.Changed = plan.Mode.From != plan.Mode.To
	plan.Response, err = json.Marshal(SourceMakeEditableResult{
		RootID: root.ID, Path: rel, PreviousMode: uint32(plan.Mode.From), Mode: uint32(plan.Mode.To),
		Writable: SourceFileWritable(uint32(plan.Mode.To)),
	})
	return plan, err
}

func locateRegularSource(p ProjectSource, rootID, path string) (projectroot.RootRef, string, error) {
	roots, err := scopedRootsForSource(p, rootID)
	if err != nil {
		return projectroot.RootRef{}, "", err
	}
	normalized := false
	for _, candidate := range roots {
		abs, rel, ok := evidence.ResolveCitationAbs(candidate.Path, path)
		if !ok {
			continue
		}
		normalized = true
		info, err := os.Stat(abs)
		if err != nil && !os.IsNotExist(err) {
			return projectroot.RootRef{}, "", fmt.Errorf("stat source: %w", err)
		}
		if err == nil && info.Mode().IsRegular() {
			return candidate, rel, nil
		}
	}
	if normalized {
		return projectroot.RootRef{}, "", ErrSourceNotFound
	}
	return projectroot.RootRef{}, "", ErrSourcePathDenied
}

// readModeTarget binds a mode plan to the bytes the file holds now, which the
// change leaves as they are.
func readModeTarget(plan *sourceMutationPlan) error {
	location := plan.location()
	if err := fseffect.RequireSingleName(location); err != nil {
		return sourceModeError(err)
	}
	file, err := fseffect.OpenRead(location)
	if err != nil {
		return sourceModeError(err)
	}
	defer func() { _ = file.Close() }()
	body, sha, err := readModeBytes(file)
	if err != nil {
		return err
	}
	plan.sourceMutationContent = sourceMutationContent{BaseSHA256: sha, AfterSHA: sha, Before: body, After: body}
	return nil
}

func readModeBytes(file *os.File) ([]byte, string, error) {
	body, err := io.ReadAll(io.LimitReader(file, SourceReadMaxBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("read source: %w", err)
	}
	if len(body) > SourceReadMaxBytes {
		return nil, "", ErrSourceWriteConflict
	}
	return body, textfile.SHA256(body), nil
}

func (p *sourceMutationPlan) location() fseffect.Location {
	return fseffect.Location{Root: p.RootPath, Rel: filepath.FromSlash(p.Path)}
}

// applySourceMode is repeatable: a file already at the target mode stays there.
func applySourceMode(plan *sourceMutationPlan) error {
	_, err := fseffect.UpdateMode(fseffect.ModeUpdateRequest{
		Location: plan.location(),
		Update:   func(os.FileMode) os.FileMode { return plan.Mode.To },
		BeforeCommit: func(file *os.File, info os.FileInfo) error {
			if mode := info.Mode().Perm(); mode != plan.Mode.From && mode != plan.Mode.To {
				return ErrSourceMutationDiverged
			}
			_, sha, err := readModeBytes(file)
			if err == nil && sha != plan.BaseSHA256 {
				err = ErrSourceWriteConflict
			}
			return err
		},
	})
	return sourceModeError(err)
}

func sourceModeError(err error) error {
	switch {
	case err == nil, isSourceDivergence(err):
		return err
	case errors.Is(err, os.ErrNotExist):
		return ErrSourceNotFound
	case errors.Is(err, fseffect.ErrInvalidPath), errors.Is(err, fseffect.ErrSymlink):
		return ErrSourcePathDenied
	}
	return fmt.Errorf("%w: %w", ErrSourcePermissionChange, err)
}

func sourceFileMode(path string) (os.FileMode, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	return info.Mode().Perm(), nil
}

// SourceFileWritable reports whether mode bits grant owner write (0200).
func SourceFileWritable(mode uint32) bool {
	return mode&0o200 != 0
}
