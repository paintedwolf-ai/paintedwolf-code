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
	"unicode/utf8"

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

type investigationActor struct {
	frame *workspace.Frame
	entry workspace.Entry
	meta  shell.Metadata
	names []string
}

// investigationActor captures one side of a transfer. The entry is set even
// when reading it failed.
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
	for _, e := range a.frame.Entries() {
		if e.RootID() != root {
			continue
		}
		a.entry = e
		// Completed workers supply read-only sources. Check write capability
		// on potential destinations without opening a writable lease.
		in, err := a.frame.ReviewOperand(e, budget, task == nil || task.Status != wire.WorkerStatusComplete)
		if err != nil {
			return a, err
		}
		a.meta, a.names, err = shell.Tables(ctx, in)
		return a, err
	}
	return a, workspace.ErrUnavailable
}

func workerLabel(task wire.WorkerTask) string {
	return cmp.Or(task.WorkerName, task.Label, task.AgentType)
}

// workerGap explains why an assigned worker offers nothing. A worker that no
// longer holds the assignment has no gap.
func (s *Lifecycle) workerGap(ctx context.Context, sess *wire.Session, profile string, task *wire.WorkerTask, a investigationActor, cause error) (*wire.InvestigationGap, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	gap := &wire.InvestigationGap{Worker: workerLabel(*task), Reason: gapReason(cause)}
	if a.entry.Key == "" {
		if withoutDatabase(cause) {
			return nil, nil
		}
		return gap, nil
	}
	_, reason, visible, err := databaseGap(ctx, a.frame, a.entry, cause, func() (*workspace.Frame, error) {
		return s.Sessions.Workspace.InvestigationFrame(ctx, sess, profile, task)
	})
	if err != nil || !visible {
		return nil, err
	}
	gap.Reason = reason
	return gap, nil
}

// investigationChoice is one offered table, or the gap an authorized worker's
// unreadable database leaves.
type investigationChoice struct {
	gap            *wire.InvestigationGap
	cause          error
	offer          wire.InvestigationOffer
	received       *shell.Commit
	matched        bool
	review         workerresults.InvestigationReview
	parent, worker shell.Invocation
}

// investigationReceipt binds an operation to its destination and reads the
// commit it made there, if any.
func investigationReceipt(ctx context.Context, dest *shell.Invocation, request wire.InvestigationTransfer) (*shell.Commit, error) {
	dest.OperationID = "worker-investigation:" + request.OperationID
	request.Action = "copy"
	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	dest.Binding = fmt.Sprintf("%x", sha256.Sum256(body))
	receipts, err := shell.Receipt(ctx, *dest)
	switch {
	case len(receipts) == 1:
		return &receipts[0], nil
	case errors.Is(err, shell.ErrOperationConflict):
		return nil, workspace.ErrConflict
	case err == nil && len(receipts) != 0:
		return nil, shell.Classify(shell.Recovery, errors.New("invalid transfer receipt"))
	}
	return nil, err
}

func (s *Lifecycle) investigationChoices(ctx context.Context, parent *wire.Session, profile, root string, retry *wire.InvestigationTransfer, visit func(investigationChoice) bool) error {
	if root == "" || s.Sessions == nil || s.Sessions.Workers == nil || s.Sessions.Profiles == nil {
		return workspace.ErrUnavailable
	}
	cards := s.Sessions.Workers.Cards
	tasks, err := cards.InvestigationTasks(ctx, parent.ProjectID, parent.ID)
	if err != nil {
		return workspace.Unreadable(err)
	}
	if len(tasks) == 0 && retry == nil {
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
	if retry != nil && retry.Adopt {
		// The parent holds this receipt, so a worker that ended or cannot be
		// read does not hide it.
		c := investigationChoice{}
		if c.parent, err = base.frame.ReviewOperand(base.entry, budget, true); err != nil {
			return err
		}
		if c.received, err = investigationReceipt(ctx, &c.parent, *retry); err != nil {
			return err
		}
		if c.received != nil {
			visit(c)
			return nil
		}
		if retry.Action == "check" {
			return workspace.ErrNoReceipt
		}
	}
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		sess, err := s.SessionStore.Get(ctx, task.ChildSessionID)
		if err != nil && !errors.Is(err, store.ErrSessionNotFound) {
			return workspace.Unreadable(err)
		}
		if err != nil || sess.ProjectID != parent.ProjectID || sess.ParentSessionID != parent.ID || sess.OwnerPersonID != parent.OwnerPersonID {
			continue
		}
		workerProfile, err := s.Sessions.Profiles.PromptToolProfile(ctx, sess)
		if err != nil {
			return workspace.Unreadable(err)
		}
		actor, err := s.investigationActor(ctx, sess, workerProfile, root, budget, &task)
		if err != nil {
			gap, failed := s.workerGap(ctx, sess, workerProfile, &task, actor, err)
			if failed != nil {
				return failed
			}
			if gap != nil && !visit(investigationChoice{gap: gap, cause: err}) {
				return nil
			}
			continue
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
		if err != nil {
			gap, failed := s.workerGap(ctx, sess, workerProfile, &task, actor, err)
			if failed != nil {
				return failed
			}
			if gap != nil && !visit(investigationChoice{gap: gap, cause: err}) {
				return nil
			}
			continue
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
			if c.received, err = investigationReceipt(ctx, dest, *retry); err != nil {
				return err
			}
			if c.received != nil {
				visit(c)
				return nil
			}
			if retry.Action == "check" {
				return workspace.ErrNoReceipt
			}
			if retry.Adopt != adopt {
				return workspace.ErrStale
			}
			c.matched = true
		}
		for _, table := range src.names {
			c.review.Table = table
			data, err := json.Marshal(c.review)
			if err != nil {
				return err
			}
			c.offer = wire.InvestigationOffer{Owner: owner, Digest: fmt.Sprintf("%x", sha256.Sum256(data)), Worker: workerLabel(task), Round: task.Round, Table: table, Adopt: adopt, SourceGeneration: src.meta.Generation, DestinationGeneration: dst.meta.Generation, Partial: src.meta.Partial}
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
	if err != nil {
		if !s.databaseFailure(w, r, err) {
			s.responses.InvalidField(w, "root_id", "investigations unavailable")
		}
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

// refuseTransfer answers a transfer that returned no commit. Only an
// unconfirmed commit asks for a receipt check; the others changed nothing.
func (s *Lifecycle) refuseTransfer(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case s.databaseFailure(w, r, err):
	case withoutDatabase(err) || shell.Kind(err) == shell.Stale || errors.Is(err, workspace.ErrNoReceipt):
		s.responses.InvalidField(w, "digest", "review is no longer current")
	default:
		s.responses.InvalidField(w, "destination", "this table cannot be copied there. Choose a new table name")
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
	if req.Action != "copy" && req.Action != "check" || uuid.Validate(req.OperationID) != nil || req.RootID == "" || len(req.Owner) != 64 || len(req.Digest) != wire.InvestigationTransferDigestMaxLength || strings.TrimSpace(req.Destination) == "" || utf8.RuneCountInString(req.Destination) > wire.InvestigationTransferDestinationMaxLength || strings.ContainsRune(req.Destination, 0) {
		s.responses.InvalidField(w, "destination", "invalid investigation transfer")
		return
	}
	if req.Action == "check" {
		if !s.beginDatabaseCheck(w, session.ID, req.OperationID) {
			return
		}
	} else {
		end, ok := s.beginDatabaseChange(w, session.ID, req.OperationID)
		if !ok {
			return
		}
		defer end()
	}
	var choice investigationChoice
	var unread error
	matched := false
	err := s.investigationChoices(sandbox.WithSessionID(r.Context(), session.ID), session, profile, req.RootID, &req, func(c investigationChoice) bool {
		if c.gap != nil {
			unread = errors.Join(unread, c.cause)
			return true
		}
		matched = matched || c.matched
		if c.received == nil && c.offer.Digest != req.Digest {
			return true
		}
		choice = c
		return false
	})
	if c := choice.received; c != nil {
		if req.Action == "check" {
			s.clearDatabaseChecked(session.ID, req.OperationID)
		}
		httpio.WriteJSON(w, http.StatusOK, wire.InvestigationReceipt{Generation: c.Generation, Partial: c.Partial})
		return
	}
	if err == nil && !matched {
		// The named worker may be one that could not be read, or one that
		// ended and took its receipt with it.
		err = unread
	}
	switch {
	case err == nil && !matched && req.Action == "check":
		s.responses.Fail(w, wire.ApiErrorCodeDatabaseCommitUnconfirmed, "the worker's database is no longer available to check")
		return
	case err != nil && refusedDatabase(err) && req.Action == "check" && !errors.Is(err, workspace.ErrNoReceipt):
		s.accessChanged(w)
		return
	case err != nil:
		s.refuseTransfer(w, r, err)
		return
	}
	if choice.offer.Digest == "" || req.Action != "copy" {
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
