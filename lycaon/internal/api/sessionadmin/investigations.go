package sessionadmin

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// unreadableInvestigation is a database its actor may still see but the host
// could not read. It is neither a refused selection nor an absent worker.
type unreadableInvestigation struct {
	reason wire.DatabaseGapReason
	cause  error
}

func (e *unreadableInvestigation) Error() string { return "read investigation: " + e.cause.Error() }
func (e *unreadableInvestigation) Unwrap() error { return e.cause }

type investigationActor struct {
	frame *workspace.Frame
	entry workspace.Entry
	meta  shell.Metadata
	names []string
}

func (s *Lifecycle) investigationActor(ctx context.Context, sess *wire.Session, profile, root string, budget relation.Budget, task *wire.WorkerTask) (investigationActor, error) {
	var a investigationActor
	if profile == "" || sess.Mode == wire.SessionModeAsk || sess.OwnerPersonID == "" {
		return a, workspace.ErrUnavailable
	}
	frame, err := s.Sessions.Workspace.InvestigationFrame(ctx, sess, profile, task)
	if err != nil {
		return a, err
	}
	a.frame = frame
	if a.frame == nil {
		return a, workspace.ErrUnavailable
	}
	for _, e := range a.frame.Entries() {
		if e.RootID() != root {
			continue
		}
		// Completed workers supply read-only sources. Check write capability
		// on potential destinations without opening a writable lease.
		in, err := a.frame.ReviewOperand(e, budget, task == nil || task.Status != wire.WorkerStatusComplete)
		if err != nil {
			return a, err
		}
		a.entry = e
		a.meta, a.names, err = shell.Tables(ctx, in)
		if err == nil {
			return a, nil
		}
		reason, visible, failed := databaseGap(ctx, a.frame, e, err)
		if failed != nil {
			return a, failed
		}
		if !visible {
			return a, workspace.ErrUnavailable
		}
		return a, &unreadableInvestigation{reason: reason, cause: err}
	}
	return a, workspace.ErrUnavailable
}

// investigationWithdrawn reports a selection the caller may not use now: an
// unknown or revoked root, a settled assignment or a changed generation.
func investigationWithdrawn(err error) bool {
	var unreadable *unreadableInvestigation
	return !errors.As(err, &unreadable) && (errors.Is(err, workspace.ErrUnavailable) || errors.Is(err, workspace.ErrStale))
}

func workerLabel(task wire.WorkerTask) string {
	return cmp.Or(task.WorkerName, task.Label, task.AgentType)
}

// investigationChoice is one offered table, or the gap an authorized worker's
// unreadable database leaves.
type investigationChoice struct {
	gap            *wire.InvestigationGap
	offer          wire.InvestigationOffer
	received       *shell.Commit
	review         workerresults.InvestigationReview
	parent, worker shell.Invocation
}

func (s *Lifecycle) investigationChoices(ctx context.Context, parent *wire.Session, profile, root string, retry *wire.InvestigationTransfer, visit func(investigationChoice) bool) error {
	if root == "" || s.Sessions == nil || s.Sessions.Workers == nil || s.Sessions.Profiles == nil {
		return workspace.ErrUnavailable
	}
	cards := s.Sessions.Workers.Cards
	tasks, err := cards.InvestigationTasks(ctx, parent.ProjectID, parent.ID)
	if err != nil {
		return err
	}
	if len(tasks) == 0 {
		return nil
	}
	budget, err := databaseBudget()
	if err != nil {
		return err
	}
	base, err := s.investigationActor(ctx, parent, profile, root, budget, nil)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		sess, err := s.SessionStore.Get(ctx, task.ChildSessionID)
		if err != nil && !errors.Is(err, store.ErrSessionNotFound) {
			return err
		}
		if err != nil || sess.ProjectID != parent.ProjectID || sess.ParentSessionID != parent.ID || sess.OwnerPersonID != parent.OwnerPersonID {
			continue
		}
		workerProfile, err := s.Sessions.Profiles.PromptToolProfile(ctx, sess)
		if err != nil {
			return err
		}
		actor, err := s.investigationActor(ctx, sess, workerProfile, root, budget, &task)
		var unreadable *unreadableInvestigation
		if errors.As(err, &unreadable) && ctx.Err() == nil {
			if !visit(investigationChoice{gap: &wire.InvestigationGap{Worker: workerLabel(task), Reason: unreadable.reason}}) {
				return nil
			}
			continue
		}
		if investigationWithdrawn(err) {
			continue
		}
		if err != nil {
			return err
		}
		adopt := task.Status == wire.WorkerStatusComplete
		src, dst := base, actor
		if adopt {
			src, dst = actor, base
		}
		c := investigationChoice{}
		c.parent, err = base.frame.ReviewOperand(base.entry, budget, adopt)
		if err != nil {
			return err
		}
		c.worker, err = actor.frame.ReviewOperand(actor.entry, budget, !adopt)
		if investigationWithdrawn(err) {
			continue
		}
		if err != nil {
			return err
		}
		c.review = workerresults.InvestigationReview{ResultHandle: task.ResultHandle, JobID: task.ID, ChildSessionID: sess.ID, Attempt: task.Attempt, ParentKey: base.entry.Key, ChildKey: actor.entry.Key, ParentGeneration: base.meta.Generation, ChildGeneration: actor.meta.Generation}
		if !adopt {
			c.review.ResultHandle = ""
		}
		owner := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%q/%q/%q/%d", base.entry.Key, actor.entry.Key, task.ID, task.Attempt))))
		if retry != nil {
			if retry.Owner != owner {
				continue
			}
			dest := &c.worker
			if retry.Adopt {
				dest = &c.parent
			}
			dest.OperationID = "worker-investigation:" + retry.OperationID
			canonical := *retry
			canonical.Action = "copy"
			body, e := json.Marshal(canonical)
			if e != nil {
				return e
			}
			dest.Binding = fmt.Sprintf("%x", sha256.Sum256(body))
			receipts, e := shell.Receipt(ctx, *dest)
			if len(receipts) == 1 {
				c.received = &receipts[0]
				visit(c)
				return nil
			}
			if errors.Is(e, shell.ErrOperationConflict) {
				return workspace.ErrConflict
			}
			if e != nil {
				return e
			}
			if len(receipts) != 0 || retry.Adopt != adopt {
				return workspace.ErrStale
			}
		}
		for _, table := range src.names {
			c.review.Table = table
			data, err := json.Marshal(c.review)
			if err != nil {
				return err
			}
			c.offer = wire.InvestigationOffer{Owner: owner, Digest: fmt.Sprintf("%x", sha256.Sum256(data)), Worker: workerLabel(task), Table: table, Adopt: adopt, SourceGeneration: src.meta.Generation, DestinationGeneration: dst.meta.Generation, Partial: src.meta.Partial}
			if !visit(c) {
				return nil
			}
		}
	}
	return nil
}

var investigationPageLimit = httpio.MustPageLimit(256, 1, 256)
var investigationCursor = pagecursor.For[string]("session-investigations")

func (s *Lifecycle) HandleListSessionInvestigations(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	session, profile, ok := s.databaseChat(w, r)
	if !ok {
		return
	}
	query, err := httpio.ReadPageQuery(r, investigationPageLimit)
	if err != nil {
		s.responses.InvalidQuery(w, err)
		return
	}
	root, _, err := httpio.SingleQueryValue(r, "root_id")
	if err != nil {
		s.responses.InvalidQuery(w, err)
		return
	}
	scope := pagecursor.Scope(session.ProjectID, session.ID, session.OwnerPersonID, profile, root)
	var resume string
	if query.Cursor != "" {
		resume, err = investigationCursor.Decode(query.Cursor, scope)
		if err != nil {
			s.responses.PageCursorError(w, r, "cursor", err)
			return
		}
	}
	var options wire.InvestigationOptions
	// Re-authorize the live list. Bind a continuation to its exact prefix
	// through the first unseen offer, including assignment and generations.
	prefix := sha256.New()
	var next string
	err = s.investigationChoices(sandbox.WithSessionID(r.Context(), session.ID), session, profile, root, nil, func(c investigationChoice) bool {
		if c.gap != nil {
			// Report a gap on the page whose offers surround it, once.
			if resume == "" {
				options.Coverage.Gaps = append(options.Coverage.Gaps, *c.gap)
			}
			return true
		}
		prefix.Write([]byte(c.offer.Digest))
		if resume != "" {
			if fmt.Sprintf("%x", prefix.Sum(nil)) != resume {
				return true
			}
			resume = ""
		}
		if len(options.Offers) == query.Limit {
			next = fmt.Sprintf("%x", prefix.Sum(nil))
			return false
		}
		options.Offers = append(options.Offers, c.offer)
		return true
	})
	if investigationWithdrawn(err) {
		s.responses.InvalidField(w, "root_id", "investigations unavailable")
		return
	}
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	if resume != "" {
		s.responses.PageCursorError(w, r, "cursor", pagecursor.ErrExpired)
		return
	}
	if next != "" {
		options.NextCursor, err = investigationCursor.Encode(scope, next)
		if err != nil {
			s.responses.InternalError(w, r, err)
			return
		}
	}
	httpio.WriteJSON(w, http.StatusOK, options)
}

// refuseTransfer answers a transfer that returned no commit. Only an uncertain
// commit asks for a receipt check; the others changed nothing.
func (s *Lifecycle) refuseTransfer(w http.ResponseWriter, r *http.Request, err error) {
	kind := shell.Kind(err)
	switch {
	case kind == shell.Uncertain:
		s.responses.InvalidField(w, "operation_id", "commit unconfirmed. Retry this same operation to check its receipt")
	case kind == shell.Stale || investigationWithdrawn(err):
		s.responses.InvalidField(w, "digest", "review is no longer current")
	case kind == shell.Admission || kind == shell.ReviewDenied || kind == shell.UnknownObject:
		s.responses.InvalidField(w, "destination", "this table cannot be copied there. Choose a new table name")
	default:
		s.responses.InternalError(w, r, err)
	}
}

func (s *Lifecycle) HandleTransferSessionInvestigation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	session, profile, ok := s.databaseChat(w, r)
	if !ok {
		return
	}
	var req wire.InvestigationTransfer
	if err := httpio.DecodeJSONLimit(w, r, &req, 4096); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if req.Action != "copy" && req.Action != "check" || uuid.Validate(req.OperationID) != nil || req.RootID == "" || len(req.Owner) != 64 || len(req.Digest) != 64 || strings.TrimSpace(req.Destination) == "" || len(req.Destination) > 256 || strings.ContainsRune(req.Destination, 0) {
		s.responses.InvalidField(w, "destination", "invalid investigation transfer")
		return
	}
	var choice investigationChoice
	err := s.investigationChoices(sandbox.WithSessionID(r.Context(), session.ID), session, profile, req.RootID, &req, func(c investigationChoice) bool {
		if c.gap != nil || c.received == nil && c.offer.Digest != req.Digest {
			return true
		}
		choice = c
		return false
	})
	if c := choice.received; c != nil {
		httpio.WriteJSON(w, http.StatusOK, wire.InvestigationReceipt{Generation: c.Generation, Partial: c.Partial})
		return
	}
	if errors.Is(err, workspace.ErrConflict) {
		s.responses.Fail(w, wire.ApiErrorCodeIdempotencyConflict, "operation_id was already used for a different investigation transfer")
		return
	}
	if err != nil && !investigationWithdrawn(err) {
		s.responses.InternalError(w, r, err)
		return
	}
	if err != nil || choice.offer.Digest == "" || req.Action != "copy" {
		s.responses.InvalidField(w, "digest", "review is no longer current")
		return
	}
	review := choice.review
	review.As = req.Destination
	dst := &choice.worker
	target := review.ChildKey
	if choice.offer.Adopt {
		dst = &choice.parent
		target = review.ParentKey
	}
	// The person elected a create-only transfer of this exact table. An
	// admission for one offer cannot execute arbitrary SQL or replace data.
	dst.AdmitWrite = func(ctx context.Context, write shell.Write) error {
		if write.RootID != target || write.Generation != choice.offer.DestinationGeneration || write.Destructive || len(write.Objects) != 1 || !strings.EqualFold(write.Objects[0], req.Destination) {
			return workspace.ErrUnavailable
		}
		return ctx.Err()
	}
	cards := s.Sessions.Workers.Cards
	transfer := cards.ForkInvestigation
	if choice.offer.Adopt {
		transfer = cards.AdoptInvestigation
	}
	res, err := transfer(sandbox.WithSessionID(r.Context(), session.ID), session.ID, review, choice.parent, choice.worker)
	// A durable commit remains authoritative if lease cleanup or later
	// delivery failed. An ambiguous commit must be reconciled by the same key.
	if len(res.Commits) == 0 && shell.Kind(err) == shell.Uncertain {
		res.Commits, _ = shell.Receipt(r.Context(), *dst)
	}
	if len(res.Commits) != 1 {
		s.refuseTransfer(w, r, err)
		return
	}
	c := res.Commits[0]
	httpio.WriteJSON(w, http.StatusOK, wire.InvestigationReceipt{Generation: c.Generation, Partial: c.Partial})
}
