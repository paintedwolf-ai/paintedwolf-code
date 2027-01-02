package store

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// EvidenceRepository persists evidence publication and its trust and custody state.
type EvidenceRepository interface {
	AbandonProgramPublication(ctx context.Context, sessionID, programID string) error
	BeginProgramPublication(ctx context.Context, sessionID, programID string) error
	RecordProgramPublicationFallback(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error
	CommitDeliveredSource(ctx context.Context, sessionID string, observation evidence.DeliveredSourceObservation) (string, error)
	DeliveredSources(ctx context.Context, sessionID, rootID, path string) ([]toolcontract.SourcePin, error)
	DeliveredSourcePaths(ctx context.Context, sessionID, rootID, folder string) ([]string, error)
	ReadPaths(ctx context.Context, sessionID string, limit int) ([]string, int, error)
	CommitEvidenceToolOutput(ctx context.Context, sessionID, projectDir, toolName string, args map[string]any, output evidence.ToolOutput, artifactID string, check evidence.DeliveryCheck) (string, string, error)
	CommitProgramHTTPProvenance(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) (string, error)
	CommitProgramPublication(ctx context.Context, sessionID, programID string) error
	CommitProgramObservation(ctx context.Context, sessionID, tool string, receipt *api.CommandProgramReceipt, content string, check evidence.DeliveryCheck) (string, error)
	EvidenceVersion(ctx context.Context, sessionID, excludeWrite string) (evidence.CustodyVersion, error)
	ExternalCustody(ctx context.Context, sessionID, excludeWrite string) (evidence.RecordedOrigins, error)
	RecoverDirectWrites(ctx context.Context) error
	ListRecoverableProgramPublications(ctx context.Context, afterProgramID string, limit int) ([]evidence.ProgramPublicationKey, error)
	LoadLedger(ctx context.Context, sessionID string) (evidence.Ledger, error)
	MarkProgramPublicationDamaged(ctx context.Context, sessionID, programID, damagedError string) error
	MarkProgramPublicationMaterialized(ctx context.Context, sessionID, programID string) error
	MarkSecretExposureOnRead(ctx context.Context, sessionID, relPath string) error
	MintWatchMatchReceiptTx(ctx context.Context, tx *sql.Tx, sessionID, projectID, delivered string) (string, error)
	RecordContact(ctx context.Context, sessionID, host string, contact evidence.Contact) error
	RescreenEvidence(ctx context.Context, sessionID string) (int, error)
	SeedSecretExposure(ctx context.Context, sessionID string) error
	SeedUntrustedContent(ctx context.Context, sessionID string) error
	SessionContacts(sessionID string) map[string]evidence.Contact
	SessionSecretExposure(ctx context.Context, sessionID string) (bool, error)
	SessionURLStanding(ctx context.Context, sessionID, rawURL string) evidence.URLStanding
	SessionUntrustedContent(sessionID string) bool
	SessionUntrustedContentResult(ctx context.Context, sessionID string) (bool, error)
	StageProgramPublication(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error
	UpsertEvidenceRecord(ctx context.Context, sessionID string, rec evidence.Record) error
}
