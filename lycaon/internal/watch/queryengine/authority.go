package queryengine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

// ErrAuthorityUnavailable is returned when a durable restore or a delivery
// lacks an authoritative evaluator or catalog binding (fail closed).
var ErrAuthorityUnavailable = errors.New("authoritative evaluator or catalog binding unavailable")

// ErrAuthorityOutage distinguishes a transient storage/resolver outage from
// durable revocation so live subscriptions are neither disclosed nor destroyed.
var ErrAuthorityOutage = errors.New("authority resolver temporarily unavailable")

// ErrAuthorityRevoked signals durable loss of principal, grant, profile,
// workspace, or root authority for a subscription.
var ErrAuthorityRevoked = errors.New("subscription authority revoked")

// errRelationRemoved is the revocation of a statement whose relation is gone.
var errRelationRemoved = fmt.Errorf("%w: relation removed", ErrAuthorityRevoked)

var errDefinitionChanged = fmt.Errorf("%w: definition changed", ErrAuthorityRevoked)

// A statement that no longer compiles ends the watch without taking back
// results that its reader is still allowed to see.
var errInvalidStatement = errors.New("invalid watch statement")

// RemovedRelation reports a replaced database as a loss of its old contents.
func RemovedRelation(name string) error { return fmt.Errorf("%w: %s", errRelationRemoved, name) }

// ErrVisibilityChanged is returned when the fires that wait were captured under
// another visibility than their reader has now.
var ErrVisibilityChanged = errors.New("waiting fires were captured under another visibility")

// ErrScreeningUnavailable is returned when secret screening authority is
// missing; persistable rows must never be retained unscreened.
var ErrScreeningUnavailable = errors.New("secret screening authority unavailable")

// authority answers what a reader may see now. It keeps nothing: every answer is
// asked anew.
type authority struct {
	evaluator SourceEvaluator
	catalog   sqlshape.CatalogView
	resolve   func(ctx context.Context, sub *Subscription) (RouteContext, error)
}

func (a authority) route(ctx context.Context, sub *Subscription) (RouteContext, error) {
	if a.resolve != nil {
		return a.resolve(ctx, sub)
	}
	return sub.Route, nil
}

// readmit rechecks that route may still read what req reads. Only an answer
// revokes: a check that failed says neither yes nor no, and is an outage.
func (a authority) readmit(ctx context.Context, route RouteContext, req sqlshape.AnalyzeRequest) (*sqlshape.Analysis, error) {
	if a.evaluator == nil || a.catalog == nil {
		return nil, ErrAuthorityUnavailable
	}
	req.ReAdmission = true
	auth, err := a.evaluator.Authorize(ctx, route, req)
	switch {
	case isAuthorityFailure(err):
		return nil, err
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrAuthorityOutage, err)
	}
	return AnalyzeStored(req, a.catalog, auth)
}

// AnalyzeStored gives every reader of a stored statement the same reason to
// stop, whether it is about to run, deliver, restore or wait for the query.
func AnalyzeStored(req sqlshape.AnalyzeRequest, catalog sqlshape.CatalogView, auth sqlshape.AuthorizerFacts) (*sqlshape.Analysis, error) {
	if len(auth.Withheld) != 0 {
		return nil, ErrAuthorityRevoked
	}
	if len(auth.Removed) != 0 {
		return nil, errRelationRemoved
	}
	if len(auth.Redefined) > 0 || auth.Compiled && !auth.Stopped && len(req.Saved.Objects) > 0 && !req.Saved.SameObjects(auth.Saved) {
		return nil, errDefinitionChanged
	}
	if err := UnservedOutage(auth); err != nil {
		return nil, err
	}
	analysis, refusal := sqlshape.Analyze(req, catalog, auth)
	switch {
	case refusal == nil:
		if len(req.Saved.Objects) != 0 && !req.Saved.SameInputs(analysis.RevisionInputs) {
			return nil, errDefinitionChanged
		}
		return analysis, nil
	case refusal.Reason == sqlshape.RefusalRelationRemoved:
		return nil, errRelationRemoved
	case refusal.CatalogReason == sqlshape.NonWatchableWithheld:
		return nil, fmt.Errorf("%w: %w", ErrAuthorityRevoked, refusal)
	default:
		return nil, fmt.Errorf("%w: %w", errInvalidStatement, &EvalError{Code: EvalErrSQLError, Message: refusal.Error()})
	}
}

// UnservedOutage reports the relations of a compiled statement that no owner
// serves at the moment. The statement passed its reader's reach.
func UnservedOutage(auth sqlshape.AuthorizerFacts) error {
	if len(auth.Unserved) == 0 {
		return nil
	}
	return fmt.Errorf("%w: no owner serves %s", ErrAuthorityOutage, strings.Join(auth.Unserved, ", "))
}

func isAuthorityFailure(err error) bool {
	return errors.Is(err, ErrAuthorityOutage) || errors.Is(err, ErrAuthorityRevoked)
}

func statementEnd(err error) TerminalReason {
	if errors.Is(err, errInvalidStatement) {
		return TerminalSQLError
	}
	if !errors.Is(err, ErrAuthorityRevoked) {
		return ""
	}
	if errors.Is(err, errDefinitionChanged) {
		return TerminalDefinitionChanged
	}
	if errors.Is(err, errRelationRemoved) {
		return TerminalRelationRemoved
	}
	return TerminalAuthorityLost
}

func savedStatement(auth sqlshape.AuthorizerFacts, analysis *sqlshape.Analysis) sqlshape.SavedStatement {
	if len(auth.Saved) == 0 {
		return sqlshape.SavedStatement{}
	}
	return sqlshape.SavedStatement{Objects: auth.Saved, Inputs: analysis.RevisionInputs}
}
