package portablepython

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

type previewSessionState struct {
	inflight int
	closing  bool
}

const previewLateCleanupTimeout = 5 * time.Second

// ActivePreviewJobs returns snapshots of all currently active supervised
// preview listeners owned by this Service.
func (s *Service) ActivePreviewJobs() []pythonadmission.PreviewListenerRecord {
	if s == nil {
		return nil
	}
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	out := make([]pythonadmission.PreviewListenerRecord, 0, len(s.activePreviews))
	for id, pl := range s.activePreviews {
		if !pl.Active() {
			delete(s.activePreviews, id)
			continue
		}
		out = append(out, pl.Record())
	}
	return out
}

// ActivePreviewJobsForSession returns snapshots of active supervised preview
// listeners owned by sessionID. Empty sessionID returns nil (fail-closed).
func (s *Service) ActivePreviewJobsForSession(sessionID string) []pythonadmission.PreviewListenerRecord {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return nil
	}
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	var out []pythonadmission.PreviewListenerRecord
	for id, pl := range s.activePreviews {
		if !pl.Active() {
			delete(s.activePreviews, id)
			continue
		}
		rec := pl.Record()
		if rec.SessionID == sessionID {
			out = append(out, rec)
		}
	}
	return out
}

// StopPreviewJob stops a supervised preview listener by its JobID and
// unregisters it from the session job registry.
func (s *Service) StopPreviewJob(ctx context.Context, jobID string) error {
	if s == nil {
		return errors.New("portable python service is not initialized")
	}
	s.previewMu.Lock()
	pl, ok := s.activePreviews[jobID]
	if ok {
		delete(s.activePreviews, jobID)
	}
	s.previewMu.Unlock()
	if !ok || pl == nil {
		return fmt.Errorf("preview job %q not found", jobID)
	}
	return pl.Stop(ctx)
}

// StopPreviewJobForSession stops a supervised preview listener only when it is
// owned by sessionID; mismatched or empty sessionID fails closed without
// stopping or removing another session's listener.
func (s *Service) StopPreviewJobForSession(ctx context.Context, sessionID, jobID string) error {
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	if s == nil {
		return fmt.Errorf("%w: portable python service is not initialized", pythonadmission.ErrPreviewJobNotFound)
	}
	if sessionID == "" || jobID == "" {
		return fmt.Errorf("%w: %q", pythonadmission.ErrPreviewJobNotFound, jobID)
	}
	s.previewMu.Lock()
	pl, ok := s.activePreviews[jobID]
	if !ok || pl == nil || pl.Record().SessionID != sessionID {
		s.previewMu.Unlock()
		return fmt.Errorf("%w: %q", pythonadmission.ErrPreviewJobNotFound, jobID)
	}
	if err := ctx.Err(); err != nil {
		s.previewMu.Unlock()
		return err
	}
	delete(s.activePreviews, jobID)
	s.previewMu.Unlock()
	return pl.Stop(ctx)
}

// StopSessionPreviewJobs stops all active supervised preview listeners owned
// by sessionID (used during session disposal/teardown) and marks any in-flight
// preview registration for sessionID as closing so it stops immediately and
// cleans up its tracking entry once drained.
func (s *Service) StopSessionPreviewJobs(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return nil
	}
	s.previewMu.Lock()
	if st := s.previewSessions[sessionID]; st != nil && st.inflight > 0 {
		st.closing = true
	} else {
		delete(s.previewSessions, sessionID)
	}
	var owned []*pythonadmission.PreviewListener
	for id, pl := range s.activePreviews {
		if pl == nil || !pl.Active() {
			delete(s.activePreviews, id)
			continue
		}
		if pl.Record().SessionID == sessionID {
			delete(s.activePreviews, id)
			owned = append(owned, pl)
		}
	}
	s.previewMu.Unlock()
	var firstErr error
	for _, pl := range owned {
		if err := pl.Stop(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Service) beginPreviewRegistration(sessionID string) bool {
	if sessionID == "" {
		return true
	}
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	if s.previewSessions == nil {
		s.previewSessions = make(map[string]*previewSessionState)
	}
	st := s.previewSessions[sessionID]
	if st != nil && st.closing {
		return false
	}
	if st == nil {
		st = &previewSessionState{}
		s.previewSessions[sessionID] = st
	}
	st.inflight++
	return true
}

func (s *Service) finishPreviewRegistration(sessionID string, pl *pythonadmission.PreviewListener) bool {
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	closing := false
	if sessionID != "" {
		if st := s.previewSessions[sessionID]; st != nil {
			closing = st.closing
			st.inflight--
			if st.inflight <= 0 {
				delete(s.previewSessions, sessionID)
			}
		}
	}
	if closing || pl == nil {
		return !closing
	}
	if s.activePreviews == nil {
		s.activePreviews = make(map[string]*pythonadmission.PreviewListener)
	}
	s.activePreviews[pl.JobID()] = pl
	return true
}

func (s *Service) executePreview(
	ctx context.Context,
	req ToolRequest,
	execID string,
	overlay *pythondocuments.OverlayAdapter,
	observer *pythonadmission.AdmissionObserver,
	stopLatch *pythonruntime.StopLatch,
	admEvidence pythonadmission.EvidenceSink,
	memAdm *pythonadmission.MemoryEvidenceStore,
	memDoc *pythondocuments.EvidenceLog,
) (*ToolResponse, error) {
	sessionID := strings.TrimSpace(req.SessionID)
	if !s.beginPreviewRegistration(sessionID) {
		err := fmt.Errorf("session %q is closing", sessionID)
		return &ToolResponse{
			ExecutionID:       execID,
			ExitCode:          1,
			CleanCompletion:   false,
			Stderr:            err.Error() + "\n",
			AdmissionEvidence: memAdm,
			DocumentEvidence:  memDoc,
		}, err
	}
	jobReg := req.Admission.JobRegistry
	if jobReg == nil {
		jobReg = s.jobRegistry
	}
	pl, err := pythonadmission.StartPreviewListener(ctx, pythonadmission.PreviewConfig{
		ExecutionID: execID,
		SessionID:   sessionID,
		CallID:      req.CallID,
		CWD:         req.CWD,
		Args:        req.Args,
		Workspace:   overlay,
		Observer:    observer,
		JobRegistry: jobReg,
		StopLatch:   stopLatch,
		Clock:       s.clock,
		Evidence:    admEvidence,
	})
	if err != nil {
		_ = s.finishPreviewRegistration(sessionID, nil)
		return &ToolResponse{
			ExecutionID:       execID,
			ExitCode:          1,
			CleanCompletion:   false,
			Stderr:            err.Error() + "\n",
			Stop:              stopLatch.Stop(),
			AdmissionEvidence: memAdm,
			DocumentEvidence:  memDoc,
		}, err
	}
	rec := pl.Record()
	if !s.finishPreviewRegistration(sessionID, pl) {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), previewLateCleanupTimeout)
		_ = pl.Stop(stopCtx)
		cancel()
		err := fmt.Errorf("session %q disposed during preview startup", sessionID)
		return &ToolResponse{
			ExecutionID:       execID,
			ExitCode:          1,
			CleanCompletion:   false,
			Stderr:            err.Error() + "\n",
			AdmissionEvidence: memAdm,
			DocumentEvidence:  memDoc,
		}, err
	}
	resp := &ToolResponse{
		ExecutionID:       execID,
		RuntimeImageID:    s.catalogManifest.ImageID,
		ExitCode:          0,
		CleanCompletion:   true,
		Stdout:            fmt.Sprintf("Serving preview %s on http://%s (directory: %s)\n", rec.JobID, rec.Address, rec.Directory),
		Preview:           pl,
		PreviewRecord:     &rec,
		AdmissionEvidence: memAdm,
		DocumentEvidence:  memDoc,
	}
	return resp, nil
}
