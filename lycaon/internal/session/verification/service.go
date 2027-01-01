package verification

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/closeoutevidence"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/transcript"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
}

type Transcript interface {
	GetMessages(ctx context.Context, id string) ([]api.Message, error)
}
type Workers interface {
	ReadTask(context.Context, string) (*api.WorkerTask, bool, error)
}
type Workflow interface {
	ActivePhaseRequiresEvidence(ctx context.Context, sessionID, evidenceType string) (bool, error)
}

// WorkspaceTrackerProvider resolves worker-workspace-scoped observation trackers and check bindings.
type WorkspaceTrackerProvider interface {
	TrackerForSession(jobID, sessionID, workspaceRoot, workspacePath string) (*observation.Tracker, string)
	BindingForCheck(jobID, sessionID, workspaceRoot, checkID string) (observation.VerificationBinding, bool)
	BindVerificationReceipt(jobID, childSessionID, workspacePath, branchRoot, checkID, checkpointID string, scopeRoots []string) (observation.VerificationBinding, bool)
}

// ObservationBindings manages session- and workspace-scoped observation trackers and check bindings.
type ObservationBindings struct {
	workspaceTrackers WorkspaceTrackerProvider
	obsMu             sync.RWMutex
	obsBindings       map[string]observation.VerificationBinding
}

// Service binds terminal verification evidence to the current source revision.
type Service struct {
	ObservationBindings
	Evidence           *closeoutevidence.Service
	sessionStore       Sessions
	transcriptStore    Transcript
	workspace          *sessionscope.Service
	transcript         *transcript.Service
	workerQueue        Workers
	workflows          Workflow
	evidenceStore      inspector.EvidenceStore
	progressStore      progress.Store
	settlements        SettlementReader
	verifyConfig       VerifyConfigResolver
	deliveries         workerdeliveries.Reader
	sourceObservations *sourceledger.Inventory
	verificationSource func(context.Context, string) (string, string)
	onSourceRun        func(ctx context.Context, sess *api.Session, producer string, run tools.SourceRunCapture)
	dataDir            string
}

func New(sessionStore Sessions, transcriptStore Transcript, workspace *sessionscope.Service, transcript *transcript.Service) *Service {
	return &Service{sessionStore: sessionStore, transcriptStore: transcriptStore, workspace: workspace, transcript: transcript}
}
func (m *Service) SetDataDir(dir string)                       { m.dataDir = strings.TrimSpace(dir) }
func (m *Service) SetProgressStore(store progress.Store)       { m.progressStore = store }
func (m *Service) SetSettlementReader(reader SettlementReader) { m.settlements = reader }

// SetDeliveries binds the reader of what worker jobs delivered.
func (m *Service) SetDeliveries(reader workerdeliveries.Reader) { m.deliveries = reader }
func (m *Service) SetWorkers(workers Workers)                   { m.workerQueue = workers }
func (m *Service) SetWorkflow(workflow Workflow)                { m.workflows = workflow }
func (m *Service) SetSourceObservations(source *sourceledger.Inventory) {
	m.sourceObservations = source
}
func (m *Service) SetRevisionSource(source func(context.Context, string) (string, string)) {
	m.verificationSource = source
}
func (m *Service) SetWorkspaceTrackers(p WorkspaceTrackerProvider) { m.workspaceTrackers = p }
func (m *Service) SetSourceRunObserver(fn func(ctx context.Context, sess *api.Session, producer string, run tools.SourceRunCapture)) {
	m.onSourceRun = fn
}

var errChatUnknown = errors.New("verification session has no chat")

func (m *Service) ReadSourceRecords(ctx context.Context, sess *api.Session) ([]evidence.Record, error) {
	if m == nil || m.evidenceStore == nil || sess == nil {
		return nil, nil
	}
	runID := sessiontree.Root(sess)
	if runID == "" {
		return nil, errChatUnknown
	}
	return m.evidenceStore.ReadAll(ctx, m.EvidenceRootFor(sess), runID, VerifySlot, evidence.GateTypeVerify)
}
func (m *Service) RequiresPhaseVerify(ctx context.Context, sessionID string) (bool, error) {
	if m == nil || m.workflows == nil {
		return false, nil
	}
	return m.workflows.ActivePhaseRequiresEvidence(ctx, sessionID, "verify")
}
