package native

import (
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// requirePublished turns an accepted edit the disk does not hold into an UnpublishedWrite. It runs
// after every retry: accepting the same edit again would repeat it.
func requirePublished(result WriteResult, err error) (WriteResult, error) {
	if err == nil && result.Accepted && !result.Saved {
		return result, &UnpublishedWrite{Result: result}
	}
	return result, err
}

// UnpublishedWrite retains an accepted edit that the open document holds and the disk does not.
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

// FileChangedOutside reports that the document kept the edit because its file changed outside it.
// Otherwise saving failed.
func (e *UnpublishedWrite) FileChangedOutside() bool { return e.Result.PublicationError == nil }

func (e *UnpublishedWrite) ProducerResult() toolcontract.ProducerResult {
	accepted, _ := e.Result.SettlementRevisions()
	return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: policycode.CommandPublicationPending, EffectCertainty: toolcontract.EffectCompleted, Evidence: toolcontract.OperationEvidence{OwnerRef: e.Result.DocumentID, Kind: toolcontract.AcceptedUnpublishedWrite, EvidenceRef: accepted, RecoveryRef: e.Result.HeldVersionID, HeldVersionID: e.Result.HeldVersionID}}
}
