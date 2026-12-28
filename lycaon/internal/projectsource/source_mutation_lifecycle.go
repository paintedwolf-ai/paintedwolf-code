package projectsource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
)

func verifySourceFileSHA256(absPath, wantSHA string) error {
	f, err := os.Open(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrSourceWriteConflict
		}
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return ErrSourceWriteConflict
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != wantSHA {
		return ErrSourceWriteConflict
	}
	return nil
}

func (s *SourceMutationService) Rename(ctx context.Context, operationID string, p ProjectSource, req SourceRenameRequest) (*SourceLifecycleResult, error) {
	return s.lifecycle(ctx, operationID, p, sourcePlanRename, req.RootID, req.From, req.To, false, req.SessionID, req.Turn, req.Prepare)
}

func (s *SourceMutationService) Copy(ctx context.Context, operationID string, p ProjectSource, req SourceCopyRequest) (*SourceLifecycleResult, error) {
	return s.lifecycle(ctx, operationID, p, sourcePlanCopy, req.RootID, req.From, req.To, false, req.SessionID, req.Turn, nil)
}

func (s *SourceMutationService) lifecycle(ctx context.Context, operationID string, p ProjectSource, kind sourcePlanKind, rootID, from, to string, recursive bool, sessionID string, turn int, prepareRename func(context.Context, SourceRenamePlan) error) (*SourceLifecycleResult, error) {
	memory, err := newSourceOperationMemory()
	if err != nil {
		return nil, err
	}

	if p == nil || len(p.SourceRoots()) == 0 {
		return nil, ErrSourceNoRoot
	}
	releaseHistory, lockErr := s.Paths.lockSourceHistory(ctx, p.SourceID())
	if lockErr != nil {
		return nil, lockErr
	}
	defer releaseHistory()

	digest, err := sourceMutationDigest(struct {
		ProjectID, Kind, RootID, From, To, SessionID string
		Recursive                                    bool
		Turn                                         int
	}{p.SourceID(), string(kind), rootID, from, to, sessionID, recursive, turn})
	if err != nil {
		return nil, err
	}
	response, err := s.execute(ctx, operationID, p.SourceID(), digest, memory, func() (*sourceMutationPlan, error) {
		root, fromAbs, fromRel, locateErr := locateLifecycleSource(p, rootID, from)
		if locateErr != nil {
			return nil, locateErr
		}
		toAbs, toRel, resolveErr := resolveLifecycleDest(root, to)
		if resolveErr != nil {
			return nil, resolveErr
		}
		if prepareRename != nil {
			if err := prepareRename(ctx, SourceRenamePlan{OperationID: operationID, RootID: root.ID, From: fromRel, To: toRel}); err != nil {
				return nil, err
			}
		}
		identity, identityErr := fspath.EntryIdentity(fromAbs)
		if identityErr != nil {
			return nil, identityErr
		}
		encoded, _ := json.Marshal(SourceLifecycleResult{RootID: root.ID, Path: toRel})
		plan := &sourceMutationPlan{
			sourceMutationPublication: sourceMutationPublication{EntryIdentity: identity},
			sourceMutationAttribution: sourceMutationAttribution{ProjectID: p.SourceID(), WorkspaceID: p.WorkspaceID(), SessionID: sessionID, Turn: turn},
			Kind:                      kind,
			RootID:                    root.ID,
			RootPath:                  root.Path,
			Path:                      toRel,
			FromPath:                  fromRel,
			ToPath:                    toRel,
			FromAbs:                   fromAbs,
			ToAbs:                     toAbs,
			Changed:                   true,
			Response:                  encoded,
		}
		info, statErr := os.Lstat(fromAbs)
		if statErr != nil {
			return nil, statErr
		}
		plan.EntryKind = sourceEntryKind(info)
		plan.AfterSize = info.Size()
		if kind == sourcePlanRename {
			plan.BeforeSize = info.Size()
			plan.BeforeMode = info.Mode()
		}
		if kind == sourcePlanCopy {
			plan.NativeTrash = &sourceTrashRecovery{}
			plan.StageAbs = filepath.Join(filepath.Dir(toAbs), ".paintedwolf-copy-"+operationID)
			if _, statErr := os.Lstat(plan.StageAbs); statErr == nil {
				return nil, ErrSourceExists
			} else if !os.IsNotExist(statErr) {
				return nil, statErr
			}
		}
		return plan, nil
	})
	if err != nil {
		return nil, err
	}
	var result SourceLifecycleResult
	if err := json.Unmarshal(response, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (s *SourceMutationService) Delete(ctx context.Context, operationID string, p ProjectSource, req SourceDeleteRequest) error {
	memory, err := newSourceOperationMemory()
	if err != nil {
		return err
	}

	if p == nil || len(p.SourceRoots()) == 0 {
		return ErrSourceNoRoot
	}
	if s == nil {
		return fmt.Errorf("source mutation service unavailable")
	}
	if err := s.validateLifecycleReplay(ctx, operationID, p); err != nil {
		return err
	}
	releaseHistory, lockErr := s.Paths.lockSourceHistory(ctx, p.SourceID())
	if lockErr != nil {
		return lockErr
	}
	defer releaseHistory()

	baseSHA := strings.ToLower(strings.TrimSpace(req.BaseSHA256))
	var digest string
	if baseSHA != "" {
		digest, err = sourceMutationDigest(struct {
			ProjectID, RootID, Path, BaseSHA256, SessionID string
			Recursive                                      bool
		}{p.SourceID(), req.RootID, req.Path, baseSHA, req.SessionID, req.Recursive})
	} else {
		// Preserve legacy operation digest when optional base_sha256 guard is omitted.
		digest, err = sourceMutationDigest(struct {
			ProjectID, RootID, Path, SessionID string
			Recursive                          bool
		}{p.SourceID(), req.RootID, req.Path, req.SessionID, req.Recursive})
	}
	if err != nil {
		return err
	}
	_, err = s.execute(ctx, operationID, p.SourceID(), digest, memory, func() (*sourceMutationPlan, error) {
		root, abs, rel, locateErr := locateLifecycleSource(p, req.RootID, req.Path)
		if locateErr != nil {
			return nil, locateErr
		}
		info, statErr := os.Lstat(abs)
		if statErr != nil {
			return nil, statErr
		}
		if baseSHA != "" {
			if !info.Mode().IsRegular() {
				return nil, ErrSourceWriteConflict
			}
			if shaErr := verifySourceFileSHA256(abs, baseSHA); shaErr != nil {
				return nil, shaErr
			}
		}
		if info.IsDir() && !req.Recursive {
			entries, readErr := os.ReadDir(abs)
			if readErr != nil {
				return nil, readErr
			}
			if len(entries) > 0 {
				return nil, ErrSourceNotEmpty
			}
		}
		plan := &sourceMutationPlan{
			sourceMutationContent:     sourceMutationContent{BeforeSize: info.Size(), BaseSHA256: baseSHA},
			sourceMutationRecovery:    sourceMutationRecovery{NativeTrash: &sourceTrashRecovery{}, Disposal: sourceDisposalTrash},
			sourceMutationAttribution: sourceMutationAttribution{ProjectID: p.SourceID(), WorkspaceID: p.WorkspaceID(), SessionID: req.SessionID, Turn: req.Turn},
			Kind:                      "delete",
			RootID:                    root.ID,
			RootPath:                  root.Path,
			Path:                      rel,
			AbsPath:                   abs,
			Recursive:                 req.Recursive,
			EntryKind:                 sourceEntryKind(info),
			Changed:                   true,
			Response:                  json.RawMessage(`{}`),
		}
		plan.EntryIdentity, statErr = fspath.EntryIdentity(abs)
		if statErr != nil {
			return nil, statErr
		}
		return plan, nil
	})
	return err
}
