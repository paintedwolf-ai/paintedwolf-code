package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Create stores a new session.
func (s *sqlSessions) Create(ctx context.Context, req api.CreateSessionRequest, projectID string) (*api.Session, error) {
	return s.CreateWithStatus(ctx, req, projectID, api.SessionStatusIdle)
}

// CreateWithStatus stores a session in a valid initial state.
func (s *sqlSessions) CreateWithStatus(ctx context.Context, req api.CreateSessionRequest, projectID string, status api.SessionStatus) (*api.Session, error) {
	if !api.IsInitialSessionStatus(status) {
		return nil, &SessionStatusTransitionError{To: status}
	}
	owner, err := people.Acting(ctx, s.core.peopleStore)
	if err != nil {
		return nil, err
	}
	return createSession(ctx, s.core, sessionCreation{ID: uuid.NewString(), OwnerPersonID: owner.ID, Status: status}, req, projectID)
}

// CreateReserved stores a root session under an ID reserved before the call.
// commit runs inside the creating transaction, after the session's created event.
func (s *sqlSessions) CreateReserved(ctx context.Context, id string, req api.CreateSessionRequest, projectID string, status api.SessionStatus, commit func(context.Context, *sql.Tx) error) (*api.Session, error) {
	if !api.IsInitialSessionStatus(status) {
		return nil, &SessionStatusTransitionError{To: status}
	}
	parsed, err := uuid.Parse(strings.TrimSpace(id))
	if err != nil {
		return nil, fmt.Errorf("reserved session id: %w", err)
	}
	owner, err := people.Acting(ctx, s.core.peopleStore)
	if err != nil {
		return nil, err
	}
	return createSession(ctx, s.core, sessionCreation{ID: parsed.String(), OwnerPersonID: owner.ID, Status: status, Commit: commit}, req, projectID)
}

var workerChatNamespace = uuid.MustParse("8f0d6a52-6c1b-4f0e-9a57-51e2b7c4d9a3")

// WorkerChatID derives a worker chat's identity from the job that asks for it.
func WorkerChatID(jobID string) string {
	return uuid.NewSHA1(workerChatNamespace, []byte(jobID)).String()
}

// CreateChild stores a child session. A job has one chat: asking again for the same job returns the
// chat that an interrupted start left.
func (s *sqlSessions) CreateChild(ctx context.Context, parent *api.Session, req api.SpawnChildRequest) (*api.Session, error) {
	if parent == nil {
		return nil, fmt.Errorf("parent session required")
	}
	child := NewChild(parent, req.AgentType)
	if child.AgentType == "" {
		return nil, fmt.Errorf("agent_type is required")
	}
	childID, jobID := uuid.NewString(), strings.TrimSpace(req.WorkerJobID)
	if jobID != "" {
		childID = WorkerChatID(jobID)
		existing, err := s.Get(ctx, childID)
		if err == nil && existing.ParentSessionID != child.ParentSessionID {
			return nil, fmt.Errorf("the chat of worker job %s belongs to another session", jobID)
		}
		if !errors.Is(err, ErrSessionNotFound) {
			return existing, err
		}
	}
	childReq := api.CreateSessionRequest{
		ProjectID:       child.ProjectID,
		WorkspaceRootID: child.WorkspaceRootID,
		Posture:         child.Posture,
		ProviderID:      child.ProviderID,
		Model:           child.Model,
	}
	var initialMessages []api.Message
	if strings.TrimSpace(req.Prompt) != "" {
		initialMessages = append(initialMessages, api.Message{
			ID: uuid.NewString(), Role: api.MessageRoleUser, Content: req.Prompt,
			Kind:     api.MessageKindWorkerAssignment,
			WorkerID: jobID, CreatedAt: time.Now().UTC(),
		})
	}
	return createSession(ctx, s.core, sessionCreation{
		ID: childID, OwnerPersonID: child.OwnerPersonID, ParentID: child.ParentSessionID, AgentType: child.AgentType,
		Status: api.SessionStatusIdle, InitialMessages: initialMessages,
	}, childReq, child.ProjectID)
}

type sessionCreation struct {
	ID              string
	OwnerPersonID   string
	ParentID        string
	AgentType       string
	Status          api.SessionStatus
	InitialMessages []api.Message
	Commit          func(context.Context, *sql.Tx) error
}

func createSession(ctx context.Context, s *sqlCore, c sessionCreation, req api.CreateSessionRequest, projectID string) (*api.Session, error) {
	ownerPersonID, parentID, agentType, status := c.OwnerPersonID, c.ParentID, c.AgentType, c.Status
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ownerPersonID == "" {
		return nil, ErrSessionOwnerRequired
	}
	providerID, model, err := normalizeSessionModelRef(req.ProviderID, req.Model)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	posture := req.Posture
	if strings.TrimSpace(string(posture)) == "" {
		posture = api.SessionPostureBuild
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		projectID = strings.TrimSpace(req.ProjectID)
	}
	if projectID == "" {
		return nil, fmt.Errorf("project_id is required")
	}
	agentType = strings.TrimSpace(agentType)
	if agentType == "" {
		agentType = defaultRootSessionAgentType(parentID)
	}
	rootID, workspacePath, err := resolveWorkspaceRoot(ctx, s, projectID, req.WorkspaceRootID)
	if err != nil {
		return nil, err
	}
	sess := &api.Session{
		ID:              c.ID,
		ProjectID:       projectID,
		OwnerPersonID:   ownerPersonID,
		WorkspaceRootID: rootID,
		WorkspacePath:   workspacePath,
		Posture:         posture,
		AgentType:       agentType,
		ProviderID:      providerID,
		Model:           model,
		Status:          status,
		ParentSessionID: parentID,
		CreatedAt:       now,
		ActivityAt:      now,
		UpdatedAt:       now,
	}

	mode, err := initialSessionMode(req.Mode)
	if err != nil {
		return nil, err
	}
	rootNull := sql.NullString{}
	if rootID != "" {
		rootNull = sql.NullString{String: rootID, Valid: true}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	if err := assignNewSessionMode(ctx, qtx, sess, mode); err != nil {
		return nil, err
	}
	modeColumn := sql.NullString{}
	if parentID == "" {
		modeColumn = db.NullString(string(mode))
	}
	if err := insertSessionWithScratchName(ctx, qtx, db.InsertSessionParams{
		ID:              sess.ID,
		ProjectID:       projectID,
		OwnerPersonID:   ownerPersonID,
		WorkspaceRootID: rootNull,
		Posture:         string(sess.Posture),
		WorkflowID:      sql.NullString{},
		WorkflowVersion: sql.NullString{},
		AgentType:       db.NullString(sess.AgentType),
		ProviderID:      db.NullString(sess.ProviderID),
		Model:           db.NullString(sess.Model),
		ParentSessionID: db.NullString(sess.ParentSessionID),
		RootSessionID:   sess.RootSessionID,
		Mode:            modeColumn,
		Title:           db.NullString(sess.Title),
		Status:          string(sess.Status),
		CreatedAt:       timelayout.Format(sess.CreatedAt),
		ActivityAt:      timelayout.Format(sess.ActivityAt),
		UpdatedAt:       timelayout.Format(sess.UpdatedAt),
	}, enginepaths.NewScratchName); err != nil {
		return nil, fmt.Errorf("insert session: %w", err)
	}
	if err := enqueueSessionEvent(ctx, s, tx, sess, api.SessionEventActionCreated); err != nil {
		return nil, err
	}
	if len(c.InitialMessages) > 0 {
		if err := appendMessagesTx(ctx, s, tx, sess.ID, c.InitialMessages...); err != nil {
			return nil, err
		}
	}
	if c.Commit != nil {
		if err := c.Commit(ctx, tx); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit session create: %w", err)
	}
	s.outbox.Notify()
	reconcileProjectSpills(ctx, s, sess.ProjectID)
	return sess, nil
}

func insertSessionWithScratchName(ctx context.Context, q *db.Queries, params db.InsertSessionParams, next func() string) error {
	for range enginepaths.ScratchNameAttempts {
		params.ScratchName = next()
		count, err := q.InsertSession(ctx, params)
		if count == 1 || err != nil {
			return err
		}
	}
	return fmt.Errorf("assign unique scratch name for session %q", params.ID)
}

func assignNewSessionMode(ctx context.Context, q *db.Queries, sess *api.Session, mode api.SessionMode) error {
	if sess.ParentSessionID == "" {
		sess.RootSessionID, sess.Mode = sess.ID, mode
		return nil
	}
	root, err := resolveEffectiveModeSQL(ctx, q, sess.ParentSessionID)
	if err != nil {
		return err
	}
	sess.RootSessionID, sess.Mode, sess.Started = root.RootSessionID, root.Mode, root.Started
	return nil
}

// Get returns a session by ID (messages loaded separately via GetMessages).
func (s *sqlSessions) Get(ctx context.Context, id string) (*api.Session, error) {
	return getSessionSQL(ctx, s.core, id)
}

func getSessionSQL(ctx context.Context, s *sqlCore, id string) (*api.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	row, err := s.queries.GetSession(ctx, id)
	if db.IsNoRows(err) {
		return nil, ErrSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	sess, err := sessionFromRow(row)
	if err != nil {
		return nil, err
	}
	if err := hydrateWorkspacePath(ctx, s, sess); err != nil {
		return nil, err
	}
	untrusted, err := sessionUntrustedContentResultSQL(ctx, s, sess.ID)
	if err != nil {
		return nil, err
	}
	sess.UntrustedContent = untrusted
	turnSource, err := (&sqlTranscript{core: s}).ReadSourceTurn(ctx, sess.ID, 0)
	if err != nil {
		return nil, err
	}
	sess.CurrentTurn = turnSource.Number
	reconcileProjectSpills(ctx, s, sess.ProjectID)
	return sess, nil
}

// List returns all sessions without their current turn.
func (s *sqlSessions) List(ctx context.Context) ([]*api.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rows, err := s.core.queries.ListSessions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*api.Session, 0, len(rows))
	for _, r := range rows {
		sess, err := sessionFromRow(db.GetSessionRow(r))
		if err != nil {
			return nil, err
		}
		if err := hydrateWorkspacePath(ctx, s.core, sess); err != nil {
			return nil, err
		}
		untrusted, err := sessionUntrustedContentResultSQL(ctx, s.core, sess.ID)
		if err != nil {
			return nil, err
		}
		sess.UntrustedContent = untrusted
		out = append(out, sess)
	}
	return out, nil
}

// ListSessionsLeftBusy returns one page of the busy sessions after the given one of
// which nothing runs in the record, without hydrating projections.
func (s *sqlSessions) ListSessionsLeftBusy(ctx context.Context, after string, limit int) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return []string{}, nil
	}
	return s.core.queries.ListSessionsLeftBusy(ctx, db.ListSessionsLeftBusyParams{After: after, PageSize: int64(limit)})
}

// ListPreparingSessionIDs returns chats whose workspace preparation has not finished.
func (s *sqlSessions) ListPreparingSessionIDs(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.core.queries.ListPreparingSessionIDs(ctx)
}

// Delete removes a session tree atomically and enqueues its deleted events.
func (s *sqlSessions) Delete(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	core := s.core
	unlock := core.lockMutation(id)
	defer unlock()
	tx, err := core.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := core.queries.WithTx(tx)
	var (
		deletedSessions []*api.Session
		spillRefs       []messageSpillRef
	)
	now := time.Now().UTC()
	removed, projectID, err := db.DeleteSessionTreeOnly(ctx, tx, id, func(treeIDs []string) error {
		deletedSessions = make([]*api.Session, 0, len(treeIDs))
		for _, treeID := range treeIDs {
			row, getErr := qtx.GetSession(ctx, treeID)
			if getErr != nil {
				return getErr
			}
			sess, mapErr := sessionFromRow(row)
			if mapErr != nil {
				return mapErr
			}
			deletedSessions = append(deletedSessions, sess)
		}
		spillRows, spillErr := qtx.ListSessionTreeSpillRefs(ctx, id)
		if spillErr != nil {
			return fmt.Errorf("list session spill references: %w", spillErr)
		}
		spillRefs = spillRefsFromTreeRows(spillRows)
		for _, treeID := range treeIDs {
			if closeErr := workerrecords.CloseForDeletedChat(ctx, qtx, treeID, now); closeErr != nil {
				return fmt.Errorf("close the chat's worker: %w", closeErr)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(removed) == 0 {
		return ErrSessionNotFound
	}
	for _, sess := range deletedSessions {
		if err := enqueueSessionEvent(ctx, core, tx, sess, api.SessionEventActionDeleted); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit session delete: %w", err)
	}
	// Logical delete and outbox events are durably committed; always run
	// post-commit invalidation, spill reclaim, and outbox delivery before
	// bounded physical reclamation.
	for _, treeID := range removed {
		invalidateUntrusted(core, treeID)
		invalidateSecretExposure(core, treeID)
		evidence.ClearUncreditedRecords(treeID)
	}
	reclaimUnreferencedSpills(ctx, core, spillRefs)
	core.outbox.Notify()
	if projectID != "" {
		if err := db.ReclaimDeletedSessionsForProject(ctx, core.db, projectID); err != nil {
			slog.WarnContext(ctx, "deleted session physical reclamation deferred to store maintenance",
				"session_id", id, "project_id", projectID, "err", err)
		}
	}
	return nil
}
