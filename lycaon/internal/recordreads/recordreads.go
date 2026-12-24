// Package recordreads settles which records a model has read by query. A record
// counts as read once a request that carried its whole content was answered.
package recordreads

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// Outcomes are the records one answered request settled for its reader. Each is
// named by its values of the relation's read identity columns.
type Outcomes struct {
	Whole    [][]string
	Screened [][]string
}

// Ledger owns the read state of one relation's records.
type Ledger interface {
	// NotReadRecords keeps the records addressed to sessionID that it has yet
	// to read. A screened record stays, because a later read supersedes that.
	NotReadRecords(ctx context.Context, sessionID string, identities [][]string) ([][]string, error)
	// SettleRecords records one answered request's outcomes for sessionID.
	SettleRecords(ctx context.Context, sessionID, responseID string, outcomes Outcomes) error
}

// Ledgers finds the ledger of each relation with read columns.
type Ledgers struct {
	byRelation map[recordrelations.Name]Ledger
}

// New binds a ledger to every relation that declares read columns. A relation
// without one, or a ledger without its relation, is a composition fault.
func New(byRelation map[recordrelations.Name]Ledger) (*Ledgers, error) {
	var errs []error
	declared := map[recordrelations.Name]bool{}
	for _, rel := range recordrelations.All() {
		if !rel.ReadColumns.Declared() {
			continue
		}
		declared[rel.Name] = true
		if byRelation[rel.Name] == nil {
			errs = append(errs, fmt.Errorf("record relation %s has read columns and no ledger", rel.Name))
		}
	}
	for name := range byRelation {
		if !declared[name] {
			errs = append(errs, fmt.Errorf("record relation %s has a ledger and no read columns", name))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &Ledgers{byRelation: byRelation}, nil
}

// NotRead keeps the records addressed to sessionID that it has yet to read.
func (l *Ledgers) NotRead(ctx context.Context, sessionID string, reads []api.CommandRecordRead) ([]api.CommandRecordRead, error) {
	var out []api.CommandRecordRead
	err := l.each(reads, func(ledger Ledger, rel recordrelations.Relation, reads []api.CommandRecordRead) error {
		kept, err := ledger.NotReadRecords(ctx, sessionID, identities(rel, reads))
		if err != nil {
			return err
		}
		keep := map[string]bool{}
		for _, identity := range kept {
			keep[recordrelations.JoinIdentity(identity...)] = true
		}
		for _, read := range reads {
			if keep[read.Identity] {
				out = append(out, read)
			}
		}
		return nil
	})
	return out, err
}

// Settle records what an answered request carried of the records in reads.
func (l *Ledgers) Settle(ctx context.Context, sessionID, responseID string, reads []api.CommandRecordRead) error {
	return l.each(reads, func(ledger Ledger, rel recordrelations.Relation, reads []api.CommandRecordRead) error {
		in := func(state string) [][]string {
			var chosen []api.CommandRecordRead
			for _, read := range reads {
				if read.State == state {
					chosen = append(chosen, read)
				}
			}
			return identities(rel, chosen)
		}
		// A command result stays in later requests, so most records repeat.
		var outcomes Outcomes
		var err error
		if outcomes.Whole, err = ledger.NotReadRecords(ctx, sessionID, in(toolcontract.RecordReadComplete)); err != nil {
			return err
		}
		if outcomes.Screened, err = ledger.NotReadRecords(ctx, sessionID, in(toolcontract.RecordReadBlocked)); err != nil {
			return err
		}
		if len(outcomes.Whole)+len(outcomes.Screened) == 0 {
			return nil
		}
		return ledger.SettleRecords(ctx, sessionID, responseID, outcomes)
	})
}

// each calls do once per relation, in the order the relations first appear.
func (l *Ledgers) each(reads []api.CommandRecordRead, do func(Ledger, recordrelations.Relation, []api.CommandRecordRead) error) error {
	var order []string
	grouped := map[string][]api.CommandRecordRead{}
	for _, read := range reads {
		if _, seen := grouped[read.Relation]; !seen {
			order = append(order, read.Relation)
		}
		grouped[read.Relation] = append(grouped[read.Relation], read)
	}
	for _, name := range order {
		rel, ok := recordrelations.Lookup(name)
		if !ok || !rel.ReadColumns.Declared() {
			// A receipt stored by another version can name a relation that no
			// longer keeps read state.
			continue
		}
		if l == nil || l.byRelation[rel.Name] == nil {
			return fmt.Errorf("record relation %s has no read ledger", name)
		}
		if err := do(l.byRelation[rel.Name], rel, grouped[name]); err != nil {
			return fmt.Errorf("read state of %s: %w", name, err)
		}
	}
	return nil
}

func identities(rel recordrelations.Relation, reads []api.CommandRecordRead) [][]string {
	var out [][]string
	seen := map[string]bool{}
	for _, read := range reads {
		if identity, ok := rel.SplitIdentity(read.Identity); ok && !seen[read.Identity] {
			seen[read.Identity] = true
			out = append(out, slices.Clone(identity))
		}
	}
	return out
}
