package pythondocuments

import (
	"context"
	"errors"
)

// RunOperation makes one publication step and records it: that it begins, and
// then its result. A step that began before a stop is not made twice. The editor
// recognizes it by its operation ID, and landed reports whether the disk already
// is what the step makes it. apply calls began immediately before its first
// effect. An error before that call leaves the step free to run later.
func RunOperation(ctx context.Context, ops OperationLedger, want OperationRecord, landed func() (PublishResult, bool), apply func(began func()) (PublishResult, error)) (PublishResult, error) {
	prior, answered, err := priorOperation(ctx, ops, want)
	if answered {
		return prior.Result, err
	}
	if want.OperationID == "" || ops == nil {
		return apply(func() {})
	}
	record := func(status OperationStatus, result PublishResult) error {
		rec := want
		rec.Status, rec.Result = status, result
		return ops.SaveOperation(ctx, rec)
	}
	if prior.Status == OperationPending {
		if !prior.recognizedBy(want) {
			return PublishResult{}, &OperationOutcomeUnresolvedError{OperationID: want.OperationID}
		}
		if landed != nil {
			if res, ok := landed(); ok {
				return res, record(OperationCommitted, res)
			}
		}
	} else if err := record(OperationPending, PublishResult{}); err != nil {
		return PublishResult{}, err
	}
	// An earlier attempt may have reached the document, so no failure of this one
	// shows that it did not.
	begun := prior.Status == OperationPending
	res, err := apply(func() { begun = true })
	if err != nil {
		var conflict *RevisionConflictError
		// When the record cannot be saved, the step stays begun, which refuses
		// a repeat instead of risking one.
		if errors.As(err, &conflict) {
			c := conflict.Conflict
			_ = record(OperationRejected, PublishResult{Conflict: &c})
		} else if !begun {
			_ = record(OperationNotApplied, PublishResult{})
		}
		return res, err
	}
	return res, record(OperationCommitted, res)
}

// priorOperation reads what is recorded for want. answered means the record or
// the error decides and the step must not run.
func priorOperation(ctx context.Context, ops OperationLedger, want OperationRecord) (prior OperationRecord, answered bool, err error) {
	if want.OperationID == "" || ops == nil {
		return OperationRecord{}, false, nil
	}
	prior, ok, err := ops.LoadOperation(ctx, want.OperationID)
	if err != nil {
		return OperationRecord{}, true, err
	}
	if !ok {
		return OperationRecord{}, false, nil
	}
	if err := prior.VerifyMatch(want); err != nil {
		return OperationRecord{}, true, err
	}
	switch prior.Status {
	case OperationPending, OperationNotApplied:
		return prior, false, nil
	case OperationCommitted:
		return prior, true, nil
	case OperationRejected:
		if prior.Result.Conflict != nil {
			return prior, true, &RevisionConflictError{Conflict: *prior.Result.Conflict}
		}
	}
	return OperationRecord{}, true, &OperationOutcomeUnresolvedError{OperationID: want.OperationID}
}

func (r OperationRecord) recognizedBy(want OperationRecord) bool {
	return r.Owner == want.Owner && (r.DocumentID == "" || r.DocumentID == want.DocumentID)
}

func diskOperation(id, operation, target, digest string) OperationRecord {
	return OperationRecord{OperationID: id, Owner: OperationOwnerDisk, Operation: operation, Target: target, InputDigest: digest}
}

// Operation identifies the write for its record.
func (r PublishWriteRequest) Operation() OperationRecord {
	return diskOperation(r.OperationID, "write", CanonicalTargetKey(r.Target), writeInputDigest(r))
}

// Operation identifies the removal for its record.
func (r PublishDeleteRequest) Operation() OperationRecord {
	return diskOperation(r.OperationID, "delete", CanonicalTargetKey(r.Target), deleteInputDigest(r))
}

// Operation identifies the move for its record.
func (r PublishMoveRequest) Operation() OperationRecord {
	return diskOperation(r.OperationID, "move", CanonicalTargetKey(r.Target), moveInputDigest(r))
}

// Operation identifies the folder creation for its record.
func (r PublishMkdirRequest) Operation() OperationRecord {
	return diskOperation(r.OperationID, "mkdir", CanonicalTargetKey(r.Target), mkdirInputDigest(r))
}

// Operation identifies the change of times for its record.
func (r PublishSetTimesRequest) Operation() OperationRecord {
	return diskOperation(r.OperationID, opSetTimes, CanonicalTargetKey(r.Target), setTimesInputDigest(r))
}
