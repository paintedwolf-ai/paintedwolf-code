package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	defaultWorkerHistoryLimit = 50
	maxWorkerHistoryLimit     = 100
)

var workerListLimit = httpio.MustPageLimit(100, 1, worker.MaxSessionPageSize)

func (s *Workers) handleListWorkers(w http.ResponseWriter, r *http.Request) {
	projectID, _, ok := requestscope.ProjectIDQuery(s.projectRegistry, s.responses, w, r)
	if !ok {
		return
	}
	sessionID, present, err := httpio.SingleQueryValue(r, "session_id")
	if err != nil {
		s.responses.InvalidQuery(w, err)
		return
	}
	if !present {
		s.responses.InvalidQueryParam(w, "session_id", "is required")
		return
	}
	status, _, err := httpio.SingleQueryValue(r, "status")
	if err != nil {
		s.responses.InvalidQuery(w, err)
		return
	}
	if status != "" && !validWorkerStatus(wire.WorkerStatus(status)) {
		s.responses.InvalidQueryParam(w, "status", "must name a worker status")
		return
	}
	scope, _, err := httpio.SingleQueryValue(r, "scope")
	if err != nil {
		s.responses.InvalidQuery(w, err)
		return
	}
	if scope != "" && scope != "direct" && scope != "family" {
		s.responses.InvalidQueryParam(w, "scope", "must be direct or family")
		return
	}
	query, err := httpio.ReadPageQuery(r, workerListLimit)
	if err != nil {
		s.responses.InvalidQuery(w, err)
		return
	}
	page, err := s.tasks.ListSessionPage(r.Context(), worker.SessionPageQuery{
		ProjectID: projectID, SessionID: sessionID, Status: wire.WorkerStatus(status),
		Family: scope == "family", Cursor: query.Cursor, Limit: query.Limit,
	})
	if errors.Is(err, pagecursor.ErrInvalid) || errors.Is(err, pagecursor.ErrExpired) {
		s.responses.PageCursorError(w, r, "cursor", err)
		return
	}
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, wire.WorkerListResponse{Workers: workerresults.PublicTasks(page.Workers), NextCursor: page.NextCursor})
}

func (s *Workers) handleWorkerHistory(w http.ResponseWriter, r *http.Request) {
	projectID, _, ok := requestscope.ProjectIDQuery(s.projectRegistry, s.responses, w, r)
	if !ok {
		return
	}
	sessionID, target, hq, ok := s.readWorkerHistoryQuery(w, r)
	if !ok {
		return
	}
	if s.sessionStore != nil {
		sess, err := s.sessionStore.Get(r.Context(), sessionID)
		if err == nil && (sess == nil || sess.ProjectID != projectID) {
			err = store.ErrSessionNotFound
		}
		if err != nil {
			if errors.Is(err, store.ErrSessionNotFound) {
				s.responses.Fail(w, wire.ApiErrorCodeSessionNotFound, "session not found")
				return
			}
			s.responses.InternalError(w, r, err)
			return
		}
	}
	if s.workerOps == nil || s.workerOps.Reader.Records == nil {
		s.responses.Fail(w, wire.ApiErrorCodeWorkerNotFound, "worker not found")
		return
	}
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	resolved, err := s.workerOps.Reader.Records.ResolveHistoryIdentity(r.Context(), actor, target)
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		s.responses.Fail(w, wire.ApiErrorCodeWorkerNotFound, "worker not found")
		return
	}
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	page, err := s.workerOps.ReadHistoryPage(r.Context(), actor, resolved, hq)
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		s.responses.Fail(w, wire.ApiErrorCodeWorkerNotFound, "worker not found")
		return
	}
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	resp, err := s.projectWorkerHistory(r.Context(), actor, page)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, resp)
}

func (s *Workers) readWorkerHistoryQuery(w http.ResponseWriter, r *http.Request) (string, string, workerops.HistoryQuery, bool) {
	sessionID, present, err := httpio.SingleQueryValue(r, "session_id")
	if err != nil {
		s.responses.InvalidQuery(w, err)
		return "", "", workerops.HistoryQuery{}, false
	}
	sessionID = strings.TrimSpace(sessionID)
	if !present || sessionID == "" {
		s.responses.InvalidQueryParam(w, "session_id", "is required")
		return "", "", workerops.HistoryQuery{}, false
	}
	if _, err := uuid.Parse(sessionID); err != nil {
		s.responses.InvalidQueryParam(w, "session_id", "must be a valid UUID")
		return "", "", workerops.HistoryQuery{}, false
	}
	target, present, err := httpio.SingleQueryValue(r, "worker")
	if err != nil {
		s.responses.InvalidQuery(w, err)
		return "", "", workerops.HistoryQuery{}, false
	}
	target = strings.TrimSpace(target)
	if !present || target == "" {
		s.responses.InvalidQueryParam(w, "worker", "is required")
		return "", "", workerops.HistoryQuery{}, false
	}
	before, ok := s.readCursorSeqQuery(w, r, "before")
	if !ok {
		return "", "", workerops.HistoryQuery{}, false
	}
	beforeRound, ok := s.readPositiveIntQuery(w, r, "before_round", 0, 0)
	if !ok {
		return "", "", workerops.HistoryQuery{}, false
	}
	limit, ok := s.readPositiveIntQuery(w, r, "limit", defaultWorkerHistoryLimit, maxWorkerHistoryLimit)
	if !ok {
		return "", "", workerops.HistoryQuery{}, false
	}
	return sessionID, target, workerops.HistoryQuery{BeforeSeq: before, BeforeRound: beforeRound, Limit: int(limit)}, true
}

func (s *Workers) readCursorSeqQuery(w http.ResponseWriter, r *http.Request, key string) (int64, bool) {
	raw, present, err := httpio.SingleQueryValue(r, key)
	if err != nil {
		s.responses.InvalidQuery(w, err)
		return 0, false
	}
	raw = strings.TrimSpace(raw)
	if !present || raw == "" {
		return 0, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 1 {
		s.responses.PageCursorError(w, r, key, pagecursor.ErrInvalid)
		return 0, false
	}
	return v, true
}

func (s *Workers) readPositiveIntQuery(w http.ResponseWriter, r *http.Request, key string, fallback, maximum int64) (int64, bool) {
	raw, present, err := httpio.SingleQueryValue(r, key)
	if err != nil {
		s.responses.InvalidQuery(w, err)
		return 0, false
	}
	raw = strings.TrimSpace(raw)
	if !present || raw == "" {
		return fallback, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 1 || (maximum > 0 && v > maximum) {
		s.responses.InvalidQueryParam(w, key, "must be a positive integer within bounds")
		return 0, false
	}
	return v, true
}

func (s *Workers) projectWorkerHistory(ctx context.Context, actor workerrecords.Actor, page workerops.HistoryPage) (wire.WorkerHistoryResponse, error) {
	records := s.workerOps.Reader.Records
	disps, err := records.Dispositions(ctx, actor, page.Worker.ID)
	if err != nil {
		return wire.WorkerHistoryResponse{}, err
	}
	dispMap := make(map[string]workerrecords.Disposition, len(disps))
	for _, d := range disps {
		dispMap[d.ResultID] = d
	}
	coordReads, err := records.Messages.Reads(ctx, actor, page.Worker.ID, actor.SessionID)
	if err != nil {
		return wire.WorkerHistoryResponse{}, err
	}
	workerReads, err := records.Messages.Reads(ctx, actor, page.Worker.ID, page.Worker.ChildSessionID)
	if err != nil {
		return wire.WorkerHistoryResponse{}, err
	}
	coordBlocks, err := records.Messages.Blocks(ctx, actor, page.Worker.ID, actor.SessionID)
	if err != nil {
		return wire.WorkerHistoryResponse{}, err
	}
	workerBlocks, err := records.Messages.Blocks(ctx, actor, page.Worker.ID, page.Worker.ChildSessionID)
	if err != nil {
		return wire.WorkerHistoryResponse{}, err
	}
	roundOpenings, err := records.Messages.LatestRoundOpenings(ctx, actor, page.Worker.ID)
	if err != nil {
		return wire.WorkerHistoryResponse{}, err
	}
	rounds := make([]wire.WorkerHistoryRound, 0, len(page.Rounds))
	for _, r := range page.Rounds {
		projected, pErr := s.projectHistoryRound(ctx, actor, r, dispMap)
		if pErr != nil {
			return wire.WorkerHistoryResponse{}, pErr
		}
		rounds = append(rounds, projected)
	}
	messages := make([]wire.WorkerHistoryMessage, 0, len(page.Messages))
	for i := len(page.Messages) - 1; i >= 0; i-- {
		m := page.Messages[i]
		messages = append(messages, projectHistoryMessage(m, coordReads, workerReads, coordBlocks, workerBlocks, roundOpenings))
	}
	return wire.WorkerHistoryResponse{
		WorkerID:       page.Worker.ID,
		Name:           page.Worker.Name,
		AgentType:      page.Worker.AgentType,
		Brief:          page.Worker.Charter.Goal,
		ChildSessionID: page.Worker.ChildSessionID,
		State:          page.State.State,
		Reason:         wire.WorkerStateReason(page.State.Reason),
		Rounds:         rounds,
		Messages:       messages,
		Before:         int(page.Before),
		BeforeRound:    int(page.BeforeRound),
	}, nil
}

func (s *Workers) projectHistoryRound(ctx context.Context, actor workerrecords.Actor, r workerrecords.Round, dispMap map[string]workerrecords.Disposition) (wire.WorkerHistoryRound, error) {
	out := wire.WorkerHistoryRound{
		Ordinal:             int(r.Ordinal),
		WorkerID:            r.JobID,
		InstructionFirstSeq: int(r.InstructionFirstSeq),
		InstructionLastSeq:  int(r.InstructionLastSeq),
		Changed:             r.Changed(),
		CheckpointID:        r.SealedCheckpoint(),
		Brief:               r.Brief,
		StartedBy:           r.StartedBy,
		NextRound:           int(r.NextRound),
		NextRefused:         r.NextRefused,
		NextRefusedReason:   workerstate.DescribeNextRefused(r.NextRefused, r.NextRefusedDetail).DenLabel,
		CreatedAt:           r.CreatedAt,
		SettledAt:           r.SettledAt,
	}
	subject, review, subjectErr := r.Subject()
	if review {
		out.ReviewOf = subject.ResultID
	}
	parentSessionID := actor.SessionID
	sourceCallID := ""
	var job wire.WorkerTask
	if s.tasks != nil {
		task, ok, err := s.tasks.ReadTask(ctx, r.JobID)
		if err != nil {
			return wire.WorkerHistoryRound{}, err
		}
		if ok && task != nil {
			job = *task
			out.Status = task.Status
			out.KeptWorkspace = task.KeptWorkspace
			out.Result = workerresults.PublicResult(task.Result)
			out.Failure = task.Failure
			if strings.TrimSpace(task.ParentSessionID) != "" {
				parentSessionID = task.ParentSessionID
			}
			sourceCallID = task.SourceCall.ID
		}
	}
	if subjectErr != nil && out.Failure == nil {
		out.Failure = jobstate.ReviewFailure(nil, "", subjectErr)
	}
	if r.SettledAt != "" && r.ResultID != "" {
		out.ResultHandle = r.ResultID
		d := dispMap[r.ResultID]
		out.ShelveReason = d.ShelveReason
		switch change := workerops.RoundChangeForJob(r, job, d); change {
		case workerstate.ResultChangeLanded:
			out.ResultDisposition = wire.WorkerResultDisposition(workerrecords.CurrentChange(workerrecords.ChangeLanded, d.UndoneAt))
		case workerstate.ResultChangeRejected:
			out.ResultDisposition = wire.WorkerResultRejected
		case workerstate.ResultChangeShelved:
			out.ResultDisposition = wire.WorkerResultShelved
		case workerstate.ResultChangeOpen:
			out.ResultDisposition = wire.WorkerResultOpen
		case workerstate.ResultChangeNone:
			if d.AccountedAt != "" {
				out.ResultDisposition = wire.WorkerResultAccounted
			} else {
				out.ResultDisposition = wire.WorkerResultUnaccounted
			}
		default:
			return wire.WorkerHistoryRound{}, fmt.Errorf("unknown round change %q", change)
		}
	}
	summary, err := s.loadRoundWorkerSummary(ctx, parentSessionID, r.JobID, sourceCallID)
	if err != nil {
		return wire.WorkerHistoryRound{}, err
	}
	out.WorkerSummary = summary
	return out, nil
}

func (s *Workers) loadRoundWorkerSummary(ctx context.Context, parentSessionID, jobID, sourceToolCallID string) (*wire.WorkerSummaryMeta, error) {
	if s.database == nil || strings.TrimSpace(parentSessionID) == "" || strings.TrimSpace(jobID) == "" {
		return nil, nil
	}
	proj, ok, err := store.LatestWorkerSummary(ctx, s.database, parentSessionID, jobID)
	if err != nil {
		return nil, err
	}
	if ok && proj.Summary != nil {
		return proj.Summary, nil
	}
	q := db.New(s.database)
	candidates := make([]string, 0, 2)
	if id := strings.TrimSpace(sourceToolCallID); id != "" {
		candidates = append(candidates, id)
	}
	hostCallID := workerresults.HostTaskCallPrefix + strings.TrimSpace(jobID)
	if len(candidates) == 0 || candidates[0] != hostCallID {
		candidates = append(candidates, hostCallID)
	}
	for _, callID := range candidates {
		raw, err := q.GetWorkerSummaryByToolCallID(ctx, db.GetWorkerSummaryByToolCallIDParams{
			SessionID:  parentSessionID,
			ToolCallID: db.NullString(callID),
		})
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, err
		}
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var meta wire.WorkerSummaryMeta
		if err := json.Unmarshal([]byte(raw), &meta); err != nil {
			return nil, err
		}
		return &meta, nil
	}
	return nil, nil
}

func projectHistoryMessage(
	m workerrecords.Message,
	coordReads, workerReads map[int64]workerrecords.MessageRead,
	coordBlocks, workerBlocks map[int64]workerrecords.MessageBlock,
	roundOpenings map[int64]int64,
) wire.WorkerHistoryMessage {
	var replyTo []int
	if len(m.ReplyTo) > 0 {
		replyTo = make([]int, len(m.ReplyTo))
		for i, seq := range m.ReplyTo {
			replyTo[i] = int(seq)
		}
	}
	out := wire.WorkerHistoryMessage{
		Seq:          int(m.Seq),
		SenderRole:   wire.WorkerMessageSenderRole(m.SenderRole),
		RoundOrdinal: int(m.RoundOrdinal),
		Body:         m.Body,
		ArtifactRef:  m.ArtifactRef,
		NeedsReply:   m.NeedsReply,
		ReplyTo:      replyTo,
		ReplyState:   m.ReplyState,
		CreatedAt:    m.CreatedAt,
	}
	reads := coordReads
	blocks := coordBlocks
	if m.RecipientRole == workerrecords.RoleWorker {
		reads = workerReads
		blocks = workerBlocks
	}
	if read, ok := reads[m.Seq]; ok && read.ReadAt != "" {
		out.Read = true
		out.ReadState = wire.WorkerMessageReadStateRead
		out.ReadAt = read.ReadAt
	} else if block, ok := blocks[m.Seq]; ok {
		out.Read = false
		out.ReadState = wire.WorkerMessageReadStateBlocked
		out.BlockedReason = wire.WorkerMessageBlockReason(block.Reason)
	} else {
		out.Read = false
		out.ReadState = wire.WorkerMessageReadStateUnread
	}
	if m.SenderRole == workerrecords.RoleCoordinator {
		if opened := roundOpenings[m.Seq]; opened > 0 && opened != m.RoundOrdinal {
			out.OpenedRound = int(opened)
		}
	}
	return out
}
