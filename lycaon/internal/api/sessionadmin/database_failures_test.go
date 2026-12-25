package sessionadmin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Each cause has one answer on every database route. A cause about the request
// is left to the route, and only a cause that leaves the commit open says so.
func TestDatabaseFailureHasOneAnswerForEachCause(t *testing.T) {
	kind := func(kind shell.ErrorKind) error { return shell.Classify(kind, errors.New("cause")) }
	source := func(reason relation.ReviewReason) error { return &workspace.SourceError{Reason: reason} }
	for name, tc := range map[string]struct {
		cause error
		code  wire.ApiErrorCode
		open  bool
	}{
		"no such database":        {cause: workspace.ErrUnavailable},
		"changed assignment":      {cause: workspace.ErrStale},
		"changed source file":     {cause: workspace.ErrSourceChanged},
		"no receipt":              {cause: workspace.ErrNoReceipt},
		"refused write":           {cause: kind(shell.ReviewDenied)},
		"invalid statement":       {cause: kind(shell.Syntax)},
		"reused operation":        {cause: workspace.ErrConflict, code: wire.ApiErrorCodeIdempotencyConflict},
		"in use":                  {cause: workspace.ErrBusy, code: wire.ApiErrorCodeDatabaseBusy},
		"folder being moved":      {cause: workspace.ErrMoving, code: wire.ApiErrorCodeDatabaseBusy},
		"resource limit":          {cause: shell.ErrQuota, code: wire.ApiErrorCodeDatabaseLimitReached},
		"contradictory data":      {cause: kind(shell.Recovery), code: wire.ApiErrorCodeDatabaseDamaged},
		"failed read":             {cause: workspace.ErrUnreadable, code: wire.ApiErrorCodeDatabaseUnreadable},
		"failure after a commit":  {cause: workspace.Unconfirmed(errors.New("cause")), code: wire.ApiErrorCodeDatabaseCommitUnconfirmed, open: true},
		"repeated commit":         {cause: kind(shell.AlreadyPublished), code: wire.ApiErrorCodeDatabaseCommitUnconfirmed, open: true},
		"unknown failure":         {cause: errors.New("cause"), code: wire.ApiErrorCodeInternalError, open: true},
		"file outside the scope":  {cause: source(relation.ReasonDestinationScope), code: wire.ApiErrorCodeDatabaseSourceRefused},
		"read-only file":          {cause: source(relation.ReasonDestinationReadOnly), code: wire.ApiErrorCodeDatabaseSourceRefused},
		"oversized file":          {cause: source(relation.ReasonDestinationTooLarge), code: wire.ApiErrorCodeDatabaseSourceRefused},
		"file no longer offered":  {cause: source(relation.ReasonDestinationUnavailable), code: wire.ApiErrorCodeDatabaseSourceRefused},
		"source not fully parsed": {cause: source(relation.ReasonIncompleteSource), code: wire.ApiErrorCodeDatabaseSourceRefused},
	} {
		t.Run(name, func(t *testing.T) {
			s := Lifecycle{responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)}}
			rec := httptest.NewRecorder()
			answered := s.databaseFailure(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil), tc.cause)
			if answered != (tc.code != "") {
				t.Fatalf("answered = %t with %s", answered, rec.Body.String())
			}
			if !answered {
				if rec.Body.Len() != 0 {
					t.Fatalf("wrote %s and left the answer to the route", rec.Body.String())
				}
				return
			}
			var failure wire.ErrorResponse
			testutil.FailErr(t, "decode answer", json.Unmarshal(rec.Body.Bytes(), &failure))
			if failure.Code != tc.code || failure.Code.IsDatabaseCommitUnsettled() != tc.open {
				t.Fatalf("answer = %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// A person reads the notice, not the handler's own words. Each reason to leave
// the source alone has a notice of its own, because each needs another step.
func TestSourceRefusalNoticeSaysWhy(t *testing.T) {
	cfg, err := usernotice.LoadNoticeDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load notices", err)
	s := Lifecycle{responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler), Notices: usernotice.NewCatalog(cfg)}}
	said := map[string]relation.ReviewReason{}
	for _, reason := range []relation.ReviewReason{"", relation.ReasonDestinationScope, relation.ReasonDestinationReadOnly, relation.ReasonDestinationTooLarge, relation.ReasonDestinationUnavailable, relation.ReasonIncompleteSource} {
		rec := httptest.NewRecorder()
		s.databaseFailure(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil), &workspace.SourceError{Reason: reason})
		var failure wire.ErrorResponse
		testutil.FailErr(t, "decode answer", json.Unmarshal(rec.Body.Bytes(), &failure))
		if failure.Message == "" || failure.Details["reason"] != string(reason) {
			t.Errorf("reason %q: %s", reason, rec.Body.String())
		}
		if other, repeated := said[failure.Message]; repeated {
			t.Errorf("reasons %q and %q read the same", reason, other)
		}
		said[failure.Message] = reason
	}
}

// A gap never says more than the read showed: only a cause that names a reason
// gives one.
func TestDatabaseGapNamesOnlyAKnownCause(t *testing.T) {
	for reason, cause := range map[wire.DatabaseGapReason]error{
		wire.DatabaseGapBusy:        workspace.ErrMoving,
		wire.DatabaseGapWriting:     workspace.ErrBusy,
		wire.DatabaseGapChanged:     workspace.ErrStale,
		wire.DatabaseGapRecovery:    shell.Classify(shell.Recovery, errors.New("cause")),
		wire.DatabaseGapLimit:       shell.ErrQuota,
		wire.DatabaseGapUnavailable: context.DeadlineExceeded,
	} {
		if got := gapReason(cause); got != reason {
			t.Errorf("gap for %v = %s, want %s", cause, got, reason)
		}
	}
}
