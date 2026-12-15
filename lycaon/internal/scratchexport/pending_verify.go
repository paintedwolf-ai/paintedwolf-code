package scratchexport

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
)

const pendingVerifySubdir = "pending-verify"

// PendingVerifyBinding binds one parked or backgrounded verify program to its
// preflighted relative scratch destination and authoritative receipt digest
// under host-owned metadata WITHOUT storing raw verify commands or arguments.
type PendingVerifyBinding struct {
	SessionID    string `json:"session_id"`
	InvocationID string `json:"invocation_id"`
	ProgramID    string `json:"program_id"`
	DestRel      string `json:"dest_rel"`
	DestBinding  string `json:"dest_binding"`
}

func pendingVerifyRel(programID string) string {
	return pendingVerifySubdir + "/" + programID + ".json"
}

// SavePendingVerifyBinding atomically writes a pending-verify binding under hostMetaRoot.
func SavePendingVerifyBinding(hostMetaRoot string, rec PendingVerifyBinding) error {
	if strings.TrimSpace(hostMetaRoot) == "" || strings.TrimSpace(rec.ProgramID) == "" {
		return fmt.Errorf("%w: host metadata root and program identity required", ErrOutcomePersistence)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: hostMetaRoot, Rel: filepath.FromSlash(pendingVerifyRel(rec.ProgramID))},
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o700,
	})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrOutcomePersistence, err)
	}
	return nil
}

// LoadPendingVerifyBinding reads a pending-verify binding under hostMetaRoot via
// a rooted descriptor. Returns (zero, false, nil) when no binding exists.
func LoadPendingVerifyBinding(hostMetaRoot, programID string) (PendingVerifyBinding, bool, error) {
	if strings.TrimSpace(hostMetaRoot) == "" || strings.TrimSpace(programID) == "" {
		return PendingVerifyBinding{}, false, nil
	}
	root, err := fseffect.OpenReadRoot(hostMetaRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return PendingVerifyBinding{}, false, nil
		}
		return PendingVerifyBinding{}, false, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.FromSlash(pendingVerifyRel(programID)))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return PendingVerifyBinding{}, false, nil
		}
		return PendingVerifyBinding{}, false, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return PendingVerifyBinding{}, false, err
	}
	var rec PendingVerifyBinding
	if err := json.Unmarshal(raw, &rec); err != nil {
		return PendingVerifyBinding{}, false, err
	}
	return rec, true, nil
}
