package projectsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/textfile"
)

func (s *SourceMutationService) Write(ctx context.Context, operationID string, p ProjectSource, req SourceWriteRequest) (*SourceWriteResult, error) {
	memory, err := newSourceOperationMemory()
	if err != nil {
		return nil, err
	}

	if p == nil || len(p.SourceRoots()) == 0 {
		return nil, ErrSourceNoRoot
	}
	digest, err := sourceMutationDigest(struct {
		ProjectID, Path, RootID, Content, Encoding, BaseSHA256, SessionID string
		Turn                                                              int
	}{p.SourceID(), req.Path, req.RootID, req.Content, req.Encoding, strings.ToLower(strings.TrimSpace(req.BaseSHA256)), req.SessionID, req.Turn})
	if err != nil {
		return nil, err
	}
	response, err := s.execute(ctx, operationID, p.SourceID(), digest, memory, func() (*sourceMutationPlan, error) {
		writePlan, planErr := planProjectSourceWrite(p, req)
		if planErr != nil {
			return nil, planErr
		}
		wire := struct {
			Path, RootID, SHA256 string
			SizeBytes            int64
		}{writePlan.Result.Path, writePlan.Result.RootID, writePlan.Result.SHA256, writePlan.Result.SizeBytes}
		encoded, marshalErr := json.Marshal(wire)
		if marshalErr != nil {
			return nil, marshalErr
		}
		root, ok := rootByID(p.SourceRoots(), writePlan.Result.RootID)
		if !ok {
			return nil, ErrSourceNotFound
		}
		return &sourceMutationPlan{
			sourceMutationContent:     sourceMutationContent{Encoding: req.Encoding, BaseSHA256: writePlan.BaseSHA256, AfterSHA: writePlan.Result.SHA256, Before: writePlan.Result.Before, After: writePlan.Result.After, AfterSize: int64(len(writePlan.Result.After))},
			sourceMutationAttribution: sourceMutationAttribution{ProjectID: p.SourceID(), WorkspaceID: p.WorkspaceID(), BranchID: p.BranchForRoot(root.ID), SessionID: req.SessionID, Turn: req.Turn},
			Kind:                      "write",
			RootID:                    writePlan.Result.RootID,
			RootPath:                  root.Path,
			OutsideParentIdentity:     writePlan.OutsideParentIdentity,
			Path:                      writePlan.Result.Path,
			AbsPath:                   writePlan.Result.AbsPath,
			Changed:                   writePlan.Result.Changed,
			Response:                  encoded,
		}, nil
	})
	if err != nil {
		return nil, err
	}
	var wire struct {
		Path, RootID, SHA256 string
		SizeBytes            int64
	}
	if err := json.Unmarshal(response, &wire); err != nil {
		return nil, err
	}
	return &SourceWriteResult{Path: wire.Path, RootID: wire.RootID, SHA256: wire.SHA256, SizeBytes: wire.SizeBytes}, nil
}

// SourceBatchWritePlan captures a multi-file change and its response.
type SourceBatchWritePlan struct {
	Writes   []SourceWriteRequest
	Response json.RawMessage
}

// SourceBatchWriteRequest plans only after checking the operation receipt.
type SourceBatchWriteRequest struct {
	Input     any
	SessionID string
	Turn      int
	Prepare   func() (SourceBatchWritePlan, error)
}

// BatchWrite commits one recoverable multi-file mutation.
func (s *SourceMutationService) BatchWrite(ctx context.Context, operationID string, p ProjectSource, req SourceBatchWriteRequest) (json.RawMessage, error) {
	memory, err := newSourceOperationMemory()
	if err != nil {
		return nil, err
	}

	if p == nil || len(p.SourceRoots()) == 0 {
		return nil, ErrSourceNoRoot
	}
	digest, err := sourceMutationDigest(struct {
		ProjectID string
		Input     any
		SessionID string
		Turn      int
	}{p.SourceID(), req.Input, strings.TrimSpace(req.SessionID), req.Turn})
	if err != nil {
		return nil, err
	}
	return s.execute(ctx, operationID, p.SourceID(), digest, memory, func() (*sourceMutationPlan, error) {
		if req.Prepare == nil {
			return nil, fmt.Errorf("source batch prepare required")
		}
		prepared, prepareErr := req.Prepare()
		if prepareErr != nil {
			return nil, prepareErr
		}
		writes := make([]sourceMutationPlan, 0, len(prepared.Writes))
		for _, write := range prepared.Writes {
			write.SessionID, write.Turn = req.SessionID, req.Turn
			planned, planErr := planProjectSourceWrite(p, write)
			if planErr != nil {
				return nil, planErr
			}
			root, ok := rootByID(p.SourceRoots(), planned.Result.RootID)
			if !ok {
				return nil, ErrSourceNotFound
			}
			writes = append(writes, sourceMutationPlan{
				sourceMutationContent:     sourceMutationContent{Encoding: write.Encoding, BaseSHA256: planned.BaseSHA256, AfterSHA: planned.Result.SHA256, Before: planned.Result.Before, After: planned.Result.After, AfterSize: int64(len(planned.Result.After))},
				sourceMutationAttribution: sourceMutationAttribution{ProjectID: p.SourceID(), WorkspaceID: p.WorkspaceID(), SessionID: req.SessionID, Turn: req.Turn},
				Kind:                      "write",
				RootID:                    planned.Result.RootID,
				RootPath:                  root.Path,
				OutsideParentIdentity:     planned.OutsideParentIdentity,
				Path:                      planned.Result.Path,
				AbsPath:                   planned.Result.AbsPath,
				Changed:                   planned.Result.Changed,
			})
		}
		return &sourceMutationPlan{
			sourceMutationAttribution: sourceMutationAttribution{ProjectID: p.SourceID(), WorkspaceID: p.WorkspaceID(), BatchID: operationID},
			Kind:                      "batch_write",
			Writes:                    writes,
			Changed:                   len(writes) > 0,
			Response:                  append(json.RawMessage(nil), prepared.Response...),
		}, nil
	})
}

func (s *SourceMutationService) Create(ctx context.Context, operationID string, p ProjectSource, req SourceEntryCreateRequest) (*SourceEntryCreateResult, error) {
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

	hasContent := req.Content != nil
	contentValue := ""
	if req.Content != nil {
		contentValue = *req.Content
	}
	encoding := strings.TrimSpace(req.Encoding)

	var digest string
	if hasContent || encoding != "" {
		digest, err = sourceMutationDigest(struct {
			ProjectID, Path, RootID, Kind, Content, Encoding, SessionID string
			HasContent                                                  bool
			Turn                                                        int
		}{p.SourceID(), req.Path, req.RootID, string(req.Kind), contentValue, encoding, req.SessionID, hasContent, req.Turn})
	} else {
		// Preserve legacy operation digest when optional payload fields are omitted.
		digest, err = sourceMutationDigest(struct {
			ProjectID, Path, RootID, Kind, SessionID string
			Turn                                     int
		}{p.SourceID(), req.Path, req.RootID, string(req.Kind), req.SessionID, req.Turn})
	}
	if err != nil {
		return nil, err
	}
	response, err := s.execute(ctx, operationID, p.SourceID(), digest, memory, func() (*sourceMutationPlan, error) {
		if req.Kind != SourceEntryFile && req.Kind != SourceEntryFolder {
			return nil, ErrSourceKindInvalid
		}
		if req.Kind == SourceEntryFolder && (hasContent || encoding != "") {
			return nil, ErrSourceKindInvalid
		}
		if hasContent && encoding == "" {
			return nil, ErrSourceEncodingInvalid
		}
		if !hasContent && encoding != "" {
			return nil, ErrSourceEncodingInvalid
		}
		pathQuery := req.Path
		if pathQuery == "" {
			return nil, ErrSourcePathInvalid
		}
		var afterBytes []byte
		var afterSHA string
		var afterSize int64
		if req.Kind == SourceEntryFile {
			if hasContent {
				encodedBytes, encErr := textfile.EncodeBounded(contentValue, encoding, textfile.LimitsForRaw(SourceWriteMaxBytes))
				if errors.Is(encErr, textfile.ErrRawTooLarge) || errors.Is(encErr, textfile.ErrTextTooLarge) {
					return nil, ErrSourceWriteTooLarge
				}
				if errors.Is(encErr, textfile.ErrBinary) {
					return nil, ErrSourceBinary
				}
				if encErr != nil {
					return nil, ErrSourceEncodingInvalid
				}
				afterBytes = encodedBytes
			} else {
				afterBytes = []byte{}
			}
			afterSHA = textfile.SHA256(afterBytes)
			afterSize = int64(len(afterBytes))
		}
		abs, rel, resolveErr := resolveFreeSourcePath(p, req.RootID, pathQuery)
		if resolveErr != nil {
			return nil, resolveErr
		}
		root, resolveErr := selectSingleSourceRoot(p, req.RootID)
		if resolveErr != nil {
			return nil, resolveErr
		}
		res := SourceEntryCreateResult{Path: rel}
		if req.Kind == SourceEntryFile {
			sizeCopy := afterSize
			res.SHA256 = afterSHA
			res.SizeBytes = &sizeCopy
		}
		encoded, _ := json.Marshal(res)
		plan := &sourceMutationPlan{
			sourceMutationRecovery:    sourceMutationRecovery{NativeTrash: &sourceTrashRecovery{}},
			sourceMutationAttribution: sourceMutationAttribution{ProjectID: p.SourceID(), WorkspaceID: p.WorkspaceID(), BranchID: p.BranchForRoot(root.ID), SessionID: req.SessionID, Turn: req.Turn},
			Kind:                      "create",
			RootID:                    root.ID,
			RootPath:                  root.Path,
			Path:                      rel,
			AbsPath:                   abs,
			EntryKind:                 req.Kind,
			Changed:                   true,
			Response:                  encoded,
		}
		if req.Kind == SourceEntryFile {
			plan.After, plan.AfterSHA, plan.AfterSize = afterBytes, afterSHA, afterSize
		}
		return plan, nil
	})
	if err != nil {
		return nil, err
	}
	var out SourceEntryCreateResult
	if err := json.Unmarshal(response, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
