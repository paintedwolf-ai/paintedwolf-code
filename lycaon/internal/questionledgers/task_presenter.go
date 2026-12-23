package questionledgers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// AdmissionLookup returns the receipt of an occurrence its destination already
// holds durably.
type AdmissionLookup func(ctx context.Context, destinationSessionID string, occurrence OccurrenceIdentity) (receiptID string, admitted bool, err error)

// TaskPresenter claims the presentation of a finished task for one
// destination. First delivery and restart recovery share it, so both settle an
// admission already on record and carry the same fenced claim.
type TaskPresenter struct {
	db       PresentationTxDB
	admitted AdmissionLookup

	mu       sync.Mutex
	inFlight map[string]struct{}
	released chan struct{}
}

func NewTaskPresenter(db PresentationTxDB, admitted AdmissionLookup) *TaskPresenter {
	return &TaskPresenter{db: db, admitted: admitted, inFlight: map[string]struct{}{}, released: make(chan struct{}, 1)}
}

// Release reports that a claim ended undelivered, or could not be made, so it
// is delivered again. It never blocks.
func (p *TaskPresenter) Release() {
	if p == nil {
		return
	}
	select {
	case p.released <- struct{}{}:
	default:
	}
}

// Released receives once after any number of releases.
func (p *TaskPresenter) Released() <-chan struct{} { return p.released }

// Retire closes a reservation whose occurrence needs no delivery.
func (p *TaskPresenter) Retire(ctx context.Context, arbitrationID string, owner PresentationOwner, reason string) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin presentation retirement: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := MarkPresentedTx(ctx, tx, arbitrationID, owner, reason); err != nil {
		return fmt.Errorf("retire presentation %s: %w", arbitrationID, err)
	}
	return tx.Commit()
}

// Claim reserves the first delivery of a finished task. A nil claim means the
// destination already has it or another delivery holds it. The caller calls
// done once it has handed the claim over.
func (p *TaskPresenter) Claim(ctx context.Context, kind TaskPresentationKind, id, destinationSessionID string) (claim *ReservedClaim, done func(), err error) {
	occ, claimantID, err := TaskOccurrence(kind, id)
	if err != nil {
		return nil, nil, err
	}
	return p.claim(ctx, occ, destinationSessionID, Claimant{Kind: ClaimantAmbient, ID: claimantID, ReceiptID: claimantID})
}

// Reclaim takes over a reservation an earlier delivery left behind, under its
// original claimant.
func (p *TaskPresenter) Reclaim(ctx context.Context, pending PendingPresentation) (claim *ReservedClaim, done func(), err error) {
	occ, err := pending.taskOccurrence()
	if err != nil {
		return nil, nil, err
	}
	return p.claim(ctx, occ, pending.DestinationSessionID, pending.claimant())
}

// SettleAdmitted closes a reservation whose destination already holds the
// occurrence, and reports whether it did.
func (p *TaskPresenter) SettleAdmitted(ctx context.Context, pending PendingPresentation) (bool, error) {
	occ, err := pending.taskOccurrence()
	if err != nil {
		return false, err
	}
	return p.settleAdmitted(ctx, occ, pending.DestinationSessionID, pending.claimant())
}

func (p PendingPresentation) taskOccurrence() (OccurrenceIdentity, error) {
	_, _, occ, ok := ParseTaskOccurrenceKey(p.OccurrenceKey)
	if !ok {
		return OccurrenceIdentity{}, fmt.Errorf("%q is not a task presentation", p.OccurrenceKey)
	}
	return occ, nil
}

func (p PendingPresentation) claimant() Claimant {
	return Claimant{Kind: p.ClaimantKind, ID: p.ClaimantID, ReceiptID: p.ReceiptID}
}

func (p *TaskPresenter) claim(ctx context.Context, occ OccurrenceIdentity, destination string, claimant Claimant) (*ReservedClaim, func(), error) {
	settled, err := p.settleAdmitted(ctx, occ, destination, claimant)
	if err != nil || settled {
		return nil, nil, err
	}
	// Only the delivery that holds the flight may take over a reservation.
	// Taking over advances the generation, which fences the earlier holder.
	key := strings.TrimSpace(destination) + "|" + occ.TaskID
	first := p.enter(key)
	done := func() {
		if first {
			p.leave(key)
		}
	}
	claimant.AllowRecovery = first
	reserved, granted, err := ReservePresentation(ctx, p.db, occ, destination, claimant)
	if err != nil || !granted {
		done()
		return nil, nil, err
	}
	return &reserved, done, nil
}

func (p *TaskPresenter) enter(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, held := p.inFlight[key]; held {
		return false
	}
	p.inFlight[key] = struct{}{}
	return true
}

func (p *TaskPresenter) leave(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.inFlight, key)
}

func (p *TaskPresenter) settleAdmitted(ctx context.Context, occ OccurrenceIdentity, destination string, claimant Claimant) (bool, error) {
	if p == nil || p.db == nil {
		return false, errors.New("presentation arbiter unavailable")
	}
	if p.admitted == nil {
		return false, nil
	}
	receipt, admitted, err := p.admitted(ctx, destination, occ)
	if err != nil {
		return false, fmt.Errorf("check durable admission of %s: %w", occ.TaskID, err)
	}
	if !admitted {
		return false, nil
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin durable admission settlement: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := ConfirmDurableAdmissionTx(ctx, tx, occ, destination, claimant, receipt); err != nil {
		return false, fmt.Errorf("confirm durable admission of %s: %w", occ.TaskID, err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit durable admission settlement: %w", err)
	}
	return true, nil
}
