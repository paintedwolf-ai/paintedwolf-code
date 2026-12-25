package mcp

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/pkg/api"
)

// errSignInExpired ends a sign-in the browser never answered.
var errSignInExpired = AdminErr(CodeSignInExpired)

// accessDenied is the RFC 6749 §4.1.2.1 code for consent refused by the person.
const accessDenied = "access_denied"

// signInRecord is how the latest sign-in with a provider ended.
type signInRecord struct {
	attempt string
	outcome api.McpSignInOutcome
	err     error
}

// end retires the pending sign-in that holds state and records how it ended. An
// attempt that was already replaced or ended keeps the record it has.
func (c *OAuthClient) end(ctx context.Context, providerID, state string, outcome api.McpSignInOutcome, err error) {
	c.mu.Lock()
	pending, ok := c.pending[providerID]
	ok = ok && pending.State == state
	if ok {
		c.endLocked(providerID, pending, outcome, err)
	}
	c.mu.Unlock()
	if ok {
		pending.listener.finish(ctx)
	}
}

func (c *OAuthClient) endLocked(providerID string, pending pendingOAuth, outcome api.McpSignInOutcome, err error) {
	delete(c.pending, providerID)
	c.ended[providerID] = signInRecord{attempt: pending.Attempt, outcome: outcome, err: err}
}

// SignIn reports the latest sign-in with a provider, or nil without one.
func (c *OAuthClient) SignIn(ctx context.Context, providerID string) *api.McpSignIn {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	pending, waiting := c.pending[providerID]
	expired := waiting && pending.expired(c.clock())
	if expired {
		c.endLocked(providerID, pending, api.McpSignInOutcomeExpired, errSignInExpired)
	}
	record, ended := c.ended[providerID]
	c.mu.Unlock()
	switch {
	case expired:
		pending.listener.finish(ctx)
	case waiting:
		return &api.McpSignIn{AttemptID: pending.Attempt, Outcome: api.McpSignInOutcomeWaiting}
	case !ended:
		return nil
	}
	row := &api.McpSignIn{AttemptID: record.attempt, Outcome: record.outcome}
	if failed, ok := errors.AsType[*AdminError](oauthErr(record.err)); ok {
		row.Code = failed.Code
	}
	return row
}

// answered finishes a sign-in with what the browser brought back.
func (c *OAuthClient) answered(ctx context.Context, providerID, projectID string, res callbackResult) error {
	if res.Err != nil {
		outcome, err := api.McpSignInOutcomeFailed, res.Err
		if refused, ok := errors.AsType[*authorizationError](res.Err); ok && refused.Code == accessDenied {
			outcome, err = api.McpSignInOutcomeDeclined, AdminWrap(CodeSignInDeclined, res.Err)
		}
		c.end(ctx, providerID, res.State, outcome, err)
		return err
	}
	err := c.Complete(ctx, providerID, projectID, OAuthCompleteRequest{Code: res.Code, State: res.State})
	if err != nil {
		// The code is good for one use and the listener takes no second answer.
		c.end(ctx, providerID, res.State, api.McpSignInOutcomeNotRedeemed, err)
	}
	return err
}
