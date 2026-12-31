package workflows

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/search"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
)

func (r *Runtime) bindEvidence(sessions sessiontree.Reader, database db.Handle, dataDir string) {
	evidenceStore := inspector.NewJSONLStore(inspector.DefaultEvidenceDir)
	simpleInspector := inspector.NewSimpleInspector(evidenceStore)
	simpleInspector.ProjectDir = func(c context.Context, runID string) (string, error) {
		runID = strings.TrimSpace(runID)
		if runID == "" {
			return "", nil
		}
		if r.Store != nil && r.Store.Runs != nil {
			if wfRun, err := r.Store.Runs.Get(c, runID); err == nil && wfRun != nil && sessions != nil {
				if sess, sErr := sessions.Get(c, wfRun.SessionID); sErr == nil && sess != nil && strings.TrimSpace(sess.ProjectID) != "" {
					return project.EnsureHostDataDir(dataDir, sess.ProjectID)
				}
			}
		}
		if sessions == nil {
			return "", nil
		}
		sess, err := sessions.Get(c, runID)
		if err != nil || sess == nil {
			return "", err
		}
		if strings.TrimSpace(sess.ProjectID) == "" {
			return "", nil
		}
		return project.EnsureHostDataDir(dataDir, sess.ProjectID)
	}
	r.Manager.Verdicts.EvidenceStore = evidenceStore
	r.Manager.SetEvidenceProjectDir(func(c context.Context, sessionID string) (string, error) {
		if sessions == nil {
			return "", nil
		}
		sess, err := sessions.Get(c, sessionID)
		if err != nil || sess == nil {
			return "", err
		}
		if strings.TrimSpace(sess.ProjectID) == "" {
			return "", nil
		}
		return project.EnsureHostDataDir(dataDir, sess.ProjectID)
	})
	r.Manager.Verdicts.OnGateEvidencePersisted = func(c context.Context, sessionID, workflowRunID string, rec evidence.Record) {
		projectID, err := search.ResolveProjectIDForSession(c, database, sessionID)
		if err != nil || projectID == "" {
			return
		}
		if err := search.ProjectGateEvidenceComplete(c, database, search.ProjectGateEvidenceInput{
			ProjectID:     projectID,
			SessionID:     sessionID,
			WorkflowRunID: workflowRunID,
			Record:        rec,
		}); err != nil {
			slog.WarnContext(c, "project gate evidence complete failed", "session_id", sessionID, "workflow_run_id", workflowRunID, "error", err)
		}
	}

	r.Evidence = evidenceStore
	r.Inspector = simpleInspector
}
