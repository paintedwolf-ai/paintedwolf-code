package history

import (
	"context"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/limits"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
}

type Transcript interface {
	GetMessage(ctx context.Context, sessionID, messageID string) (api.Message, error)
	GetMessages(ctx context.Context, id string) ([]api.Message, error)
	GetTranscriptPage(ctx context.Context, id string, q api.TranscriptPageQuery) (api.SessionTranscriptPage, error)
	ReadMessageWindow(ctx context.Context, id string, window messageview.MessageWindow) ([]api.Message, error)
	ReadSourceTurn(ctx context.Context, id string, number int) (messageview.SourceTurn, error)
}

// Compaction is the compaction store. Every projection reads one consistent
// history snapshot from it.
type Compaction interface {
	store.HistorySnapshotReader
	CompactionPrefixStable(ctx context.Context, sessionID string, throughOrd int64, throughID string, sinceSeq int64) (bool, error)
	CompactionViewCurrent(ctx context.Context, sessionID string, coveredThroughOrd int64, coveredThroughID string, sourceSeq int64) (bool, error)
	CompactionSourceChanges(ctx context.Context, sessionID string, view store.CompactionView) ([]string, bool, error)
	TranscriptSeq(ctx context.Context, sessionID string) (int64, error)
	GetChunkProjection(ctx context.Context, sessionID, messageID string) (messageview.ChunkProjection, bool, error)
	GetCompactionAttempt(ctx context.Context, sessionID string) (messageview.CompactionAttempt, bool, error)
	GetCompactionView(ctx context.Context, sessionID string) (*store.CompactionView, bool, error)
	PutChunkProjection(ctx context.Context, sessionID, messageID string, projection messageview.ChunkProjection) error
	PutCompactionAttempt(ctx context.Context, sessionID string, attempt messageview.CompactionAttempt) error
	PutCompactionView(ctx context.Context, sessionID string, view store.CompactionView) error
	StagePendingCompactionEnrichment(ctx context.Context, sessionID string, candidate store.PendingCompactionEnrichment) (bool, error)
	GetPendingCompactionEnrichment(ctx context.Context, sessionID string) (*store.PendingCompactionEnrichment, bool, error)
	PromotePendingCompactionEnrichment(ctx context.Context, sessionID string, expected store.PendingCompactionEnrichment) (bool, error)
}

// Service projects bounded history and schedules durable compaction.
type Service struct {
	sessionStore      Sessions
	transcriptStore   Transcript
	compactionStore   Compaction
	Gate              *lifecycle.State
	Workspace         *sessionscope.Service
	Limits            *limits.Service
	Compactor         compaction.ContextCompactor
	Runner            *Runner
	router            *llm.StaticModelRouter
	dataDir           string
	scratch           *scratch.Folders
	calibration       scopedstore.LRU[tokenCalibration]
	refusals          refusedSizes
	synthesisAttempts scopedstore.LRU[synthesisSource]
	enrichment        pendingEnrichment
	cutoffs           cutoffTracker
	continuity        continuityTracker
	recordsReadable   func(context.Context, *api.Session) bool
}

func New(sessionStore Sessions, transcriptStore Transcript, compactionStore Compaction, gate *lifecycle.State, workspace *sessionscope.Service, limits *limits.Service, router *llm.StaticModelRouter, recordsReadable func(context.Context, *api.Session) bool) *Service {
	return &Service{sessionStore: sessionStore, transcriptStore: transcriptStore, compactionStore: compactionStore, Gate: gate, Workspace: workspace, Limits: limits, router: router, Runner: NewRunner(), recordsReadable: recordsReadable}
}
func (m *Service) SetCompactor(compactor compaction.ContextCompactor) {
	m.Compactor = compactor
	m.Limits.SetFallback(compactor)
}
func (m *Service) SetDataDir(dir string)               { m.dataDir = dir }
func (m *Service) SetScratch(folders *scratch.Folders) { m.scratch = folders }

// ForgetSessionState releases calibration, cutoff, and attempt records after a reset or eviction.
func (m *Service) ForgetSessionState(sessionID string) {
	m.calibration.Delete(sessionID)
	m.refusals.held.Delete(sessionID)
	m.synthesisAttempts.Delete(sessionID)
	m.enrichment.prefixReplaced(sessionID)
	m.cutoffs.forget(sessionID)
	m.continuity.forget(sessionID)
	if m.Runner != nil {
		m.Runner.attempts.forget(sessionID)
	}
}
