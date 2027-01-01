package promptsource

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessioncatalog "github.com/lycaon/lycaon/internal/session/catalog"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/session/naming"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	sessionverification "github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

// CitationFolders names every attached folder of a session and its active one.
type CitationFolders interface {
	CitationRoots(ctx context.Context, sess *api.Session) (evidence.CitationRoots, error)
}

// ScratchFolders names the scratch folder of a session.
type ScratchFolders interface {
	ScratchDir(ctx context.Context, sess *api.Session) string
}

type Tools struct {
	Results       *ToolResults
	Catalog       *sessioncatalog.Service
	Folders       CitationFolders
	Scratch       ScratchFolders
	DataDir       string
	Feedback      *policyfeedback.Service
	Guards        *turnguards.Service
	History       *history.Service
	Invocations   invocation.Recorder
	Naming        *naming.Service
	Presence      *agentpresence.Tracker
	Processes     *processcontrol.Service
	Projects      project.Registry
	SessionStore  Sessions
	EvidenceStore Evidence
	Deliveries    *workerdeliveries.Store
	Verification  *sessionverification.Service
	Visual        visual.Store
	Workers       workeroutcomes.CycleLedger
	Workspace     *sessionscope.Service
}

func (m *Tools) Build() promptloop.ToolsDeps {
	deps := promptloop.ToolsDeps{
		DataDir:       m.DataDir,
		Invocations:   m.Invocations,
		VisualStore:   m.Visual,
		AgentPresence: m.Presence,
		DesignateProjectCover: func(ctx context.Context, projectID, rootSessionID, artifactID string) error {
			if m.Visual == nil || m.Projects == nil {
				return nil
			}
			err := visual.DesignateCover(ctx, m.Visual, project.CoverBinding{Registry: m.Projects},
				func(ctx context.Context, sessionID string) (string, error) {
					sess, err := m.SessionStore.Get(ctx, sessionID)
					if err != nil {
						return "", err
					}
					return sess.ProjectID, nil
				},
				visual.DesignateRequest{
					ProjectID:     projectID,
					RootSessionID: rootSessionID,
					ArtifactID:    artifactID,
				},
			)
			if err == nil {
				m.Naming.PublishProject(ctx, projectID)
			}
			return err
		},
		ProgramReach:     m.Guards.ProgramTable,
		BlockPlane:       &toolfeedback.BlockPlane{Pipeline: m.Results.Policy.Pipeline, Renderer: m.Feedback.Renderer()},
		BeforeToolRun:    m.Guards.BeforeTool,
		AfterToolRun:     m.Results.AfterTool,
		SealWorkerReport: m.Deliveries.Seal,
		EnrichToolOutput: m.Results.EnrichTool,
	}
	if m.SessionStore != nil {
		deps.CommitProgramObservation = m.EvidenceStore.CommitProgramObservation
	}
	deps.CommitEvidenceToolResult = func(ctx context.Context, sessionID string, sess *api.Session, toolName string, args map[string]any, output evidence.ToolOutput, artifactID string, check evidence.DeliveryCheck) (string, string, error) {
		if m == nil || sess == nil {
			return "", output.Body, nil
		}
		roots, err := m.Folders.CitationRoots(ctx, sess)
		if err != nil {
			return "", output.Body, err
		}
		handle, patched, err := m.EvidenceStore.CommitEvidenceToolOutput(ctx, sessionID, roots.ProjectDir, toolName, args, output, artifactID, check)
		if err == nil && handle != "" && artifactID == "" {
			err = m.shareCustodyWithChat(ctx, sessionID, roots, projectroot.SessionAreas{Scratch: m.Scratch.ScratchDir(ctx, sess)}, toolName, args, output, evidence.Origin{SessionID: sessionID, Handle: handle})
		}
		return handle, patched, err
	}
	deps.RecordSourceRunEvidence = m.Verification.RecordSourceRunEvidence
	deps.PolicyCode = m.Catalog.PolicyCode

	deps.CompactOversizedToolResults = func(ctx context.Context, sessionID string, sess *api.Session) error {
		if m == nil {
			return nil
		}
		return m.History.ScheduleChunks(ctx, sess)
	}
	deps.CompactToolWire = func(ctx context.Context, sess *api.Session, toolName, content string, opts compaction.CompactToolWireOpts) (string, *api.CompactedChunkMeta) {
		if m == nil {
			return content, nil
		}
		return m.History.ToolWire(ctx, sess, toolName, content, opts)
	}
	deps.ReloadHistory = func(ctx context.Context, sessionID string, sess *api.Session) ([]api.Message, error) {
		if m == nil {
			return nil, fmt.Errorf("session store not configured")
		}
		return m.History.Reload(ctx, sessionID, sess)
	}

	return deps
}

// shareCustodyWithChat records in the chat's ledger the external custody a
// worker's tool result placed on workspace paths, so the chat reading those
// files later knows where their content came from. The chat did not read the
// content itself, so this is custody, not ingestion. source names the result.
func (m *Tools) shareCustodyWithChat(ctx context.Context, sessionID string, roots evidence.CitationRoots, areas projectroot.SessionAreas, toolName string, args map[string]any, output evidence.ToolOutput, source evidence.Origin) error {
	chatID, err := sessiontree.RootOf(ctx, m.SessionStore, sessionID)
	if err != nil {
		return err
	}
	if chatID == "" || chatID == sessionID {
		return nil
	}
	rec := evidence.BuildEvidenceRecord(roots, toolName, args, output)
	if !rec.Custody.External {
		return nil
	}
	urls := evidence.ObservedURLsForRecord(rec)
	if urls == nil {
		urls = []string{}
	}
	var origins []evidence.FileOrigin
	for _, file := range rec.OriginFiles(sessionID, areas) {
		origins = append(origins, evidence.FileOrigin{File: file, External: true, URLs: urls})
	}
	if len(origins) == 0 {
		return nil
	}
	_, err = m.EvidenceStore.CommitProgramHTTPProvenance(ctx, evidence.ProgramProvenanceTarget{SessionID: chatID}, evidence.ProgramHTTPProvenance{
		Origins: origins,
		Origin:  source,
	})
	return err
}
