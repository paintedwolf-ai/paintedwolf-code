package requestscope

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/project/worktrees"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// CheckoutRefusal names why a checkout cannot be used. A record that could not
// be read says nothing about the folder, so it never reads as a missing one.
func CheckoutRefusal(ctx context.Context, err error) (wire.ApiErrorCode, string, bool) {
	switch {
	case errors.Is(err, worktrees.ErrCheckoutNotFound):
		return wire.ApiErrorCodeWorktreeNotFound, "That checkout is not registered for this repository.", true
	case errors.Is(err, worktrees.ErrCheckoutRetired), errors.Is(err, worktrees.ErrCheckoutUnavailable):
		return wire.ApiErrorCodeWorktreeUnavailable, "That checkout is no longer available on disk.", true
	case errors.Is(err, worktrees.ErrCheckoutUnread):
		slog.ErrorContext(ctx, "worktree records could not be read", "err", err)
		return wire.ApiErrorCodeWorktreeUnreadable, "Painted Wolf Code could not read its records of this worktree.", true
	}
	return "", "", false
}

// FailCheckout answers a request whose checkout cannot be used, and any other
// failure as an internal error.
func FailCheckout(responses *httpio.Responder, w http.ResponseWriter, r *http.Request, err error) {
	if code, message, ok := CheckoutRefusal(r.Context(), err); ok {
		responses.Fail(w, code, message)
		return
	}
	responses.InternalError(w, r, err)
}
