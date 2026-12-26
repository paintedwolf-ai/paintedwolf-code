package native

import (
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// UnpublishedWrite retains an accepted editor effect when its disk save fails.
// The command stops here; the held revision remains the recovery authority.
type UnpublishedWrite struct {
	Result     WriteResult
	rejectOnce sync.Once
	reject     *toolrejection.ToolReject
}

// CommittedWrite is an error that came after the file held its new content.
type CommittedWrite struct {
	SHA256 string
	Cause  error
}

func (e *CommittedWrite) Error() string { return e.Cause.Error() }
func (e *CommittedWrite) Unwrap() error { return e.Cause }

func committedWriteError(result fseffect.Result, err error) error {
	if err == nil || !result.Publication.Committed() {
		return err
	}
	return &CommittedWrite{SHA256: result.SHA256, Cause: err}
}

func (e *UnpublishedWrite) Error() string { return policycode.CommandPublicationPending.String() }
func (e *UnpublishedWrite) Unwrap() []error {
	e.rejectOnce.Do(func() {
		e.reject = &toolrejection.ToolReject{Code: policycode.CommandPublicationPending, Data: map[string]any{"path": e.Result.Path, "document_id": e.Result.DocumentID, "held_version_id": e.Result.HeldVersionID}}
	})
	causes := []error{e.reject}
	if e.Result.PublicationError != nil {
		causes = append(causes, e.Result.PublicationError)
	}
	return causes
}
func (e *UnpublishedWrite) ProducerResult() toolcontract.ProducerResult {
	accepted, _ := e.Result.SettlementRevisions()
	return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: policycode.CommandPublicationPending, EffectCertainty: toolcontract.EffectCompleted, Evidence: toolcontract.OperationEvidence{OwnerRef: e.Result.DocumentID, Kind: toolcontract.AcceptedUnpublishedWrite, EvidenceRef: accepted, RecoveryRef: e.Result.HeldVersionID, HeldVersionID: e.Result.HeldVersionID}}
}
