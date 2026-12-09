package pythonevidence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// MaxReceiptEntries caps each list in a stored PythonReceipt.
const MaxReceiptEntries = 1000

// ErrReceiptNotFound is returned when no durable Python receipt exists for an execution ID.
var ErrReceiptNotFound = errors.New("python receipt not found")

// ReceiptStore persists and loads durable, bounded, screened Python receipts.
type ReceiptStore interface {
	SavePythonReceipt(ctx context.Context, receipt PythonReceipt) error
	LoadPythonReceipt(ctx context.Context, executionID string) (PythonReceipt, string, error)
}

// ReceiptReader loads durable Python receipts for serving receipt documents and search.
type ReceiptReader interface {
	LoadPythonReceipt(ctx context.Context, executionID string) (PythonReceipt, string, error)
}

// ReceiptStop is the bounded, screened stop fact retained on a PythonReceipt.
// Diagnostic fields from pythonruntime.TerminalStop (such as Redirects or
// ControlledHeader) are excluded.
type ReceiptStop struct {
	Code   policycode.Code `json:"code"`
	Reason string                 `json:"reason,omitempty"`
	At     *time.Time             `json:"at,omitempty"`
}

// PythonReceipt is the single bounded, screened durable receipt persisted at
// settlement for one Portable Python execution.
type PythonReceipt struct {
	ExecutionID           string                  `json:"execution_id"`
	CallID                string                  `json:"call_id,omitempty"`
	SessionID             string                  `json:"session_id"`
	CheckoutID            string                  `json:"checkout_id,omitempty"`
	Actor                 string                  `json:"actor"`
	View                  string                  `json:"view"`
	Surface               string                  `json:"surface,omitempty"`
	RuntimeImageID        string                  `json:"runtime_image_id,omitempty"`
	CleanCompletion       bool                    `json:"clean_completion"`
	ExitCode              int                     `json:"exit_code"`
	Stop                  *ReceiptStop            `json:"stop,omitempty"`
	StartedAt             time.Time               `json:"started_at"`
	CompletedAt           time.Time               `json:"completed_at"`
	Reads                 []ReceiptRead           `json:"reads,omitempty"`
	ReadsOmitted          int                     `json:"reads_omitted,omitempty"`
	Changes               []ReceiptChange         `json:"changes,omitempty"`
	ChangesOmitted        int                     `json:"changes_omitted,omitempty"`
	Conflicts             []ReceiptConflict       `json:"conflicts,omitempty"`
	ConflictsOmitted      int                     `json:"conflicts_omitted,omitempty"`
	FailedAttempts        []ReceiptFailedAttempt  `json:"failed_attempts,omitempty"`
	FailedAttemptsOmitted int                     `json:"failed_attempts_omitted,omitempty"`
	Refusals              []ReceiptRefusal        `json:"refusals,omitempty"`
	RefusalsOmitted       int                     `json:"refusals_omitted,omitempty"`
	Network               []ReceiptNetworkRequest `json:"network,omitempty"`
	NetworkOmitted        int                     `json:"network_omitted,omitempty"`
}

// ExecutionScope reconstructs the execution record used by AuthorizeExecutionAccess.
func (r PythonReceipt) ExecutionScope() ExecutionRecord {
	return ExecutionRecord{
		ExecutionID:     r.ExecutionID,
		CallID:          r.CallID,
		SessionID:       r.SessionID,
		CheckoutID:      r.CheckoutID,
		Actor:           r.Actor,
		View:            r.View,
		Surface:         r.Surface,
		RuntimeImageID:  r.RuntimeImageID,
		StartedAt:       r.StartedAt,
		CompletedAt:     r.CompletedAt,
		CleanCompletion: r.CleanCompletion,
		ExitCode:        r.ExitCode,
	}
}

// ReceiptRead records one workspace or attached-folder file whose bytes were
// delivered to the script, collapsed by file and revision.
type ReceiptRead struct {
	Target         pythonruntime.CanonicalTarget `json:"target"`
	Revision       string                        `json:"revision"`
	BytesDelivered int64                         `json:"bytes_delivered"`
	UnsavedDraft   bool                          `json:"unsaved_draft,omitempty"`
}

// ReceiptChange records one landed workspace change with a committed revision.
type ReceiptChange struct {
	OperationID       string                         `json:"operation_id"`
	Operation         string                         `json:"operation"`
	Target            pythonruntime.CanonicalTarget  `json:"target"`
	PreviousTarget    *pythonruntime.CanonicalTarget `json:"previous_target,omitempty"`
	IsDir             bool                           `json:"is_dir,omitempty"`
	BaseRevision      string                         `json:"base_revision,omitempty"`
	CommittedRevision string                         `json:"committed_revision"`
	BytesWritten      int64                          `json:"bytes_written,omitempty"`
}

// ReceiptConflict records one settlement revision conflict.
type ReceiptConflict struct {
	OperationID      string                        `json:"operation_id"`
	Operation        string                        `json:"operation"`
	Target           pythonruntime.CanonicalTarget `json:"target"`
	ExpectedRevision string                        `json:"expected_revision"`
	ActualRevision   string                        `json:"actual_revision"`
	StopCode         policycode.Code        `json:"stop_code"`
}

// ReceiptFailedAttempt records one settlement attempt that did not commit a
// revision and was not a revision conflict.
type ReceiptFailedAttempt struct {
	OperationID    string                         `json:"operation_id"`
	Operation      string                         `json:"operation"`
	Target         pythonruntime.CanonicalTarget  `json:"target"`
	PreviousTarget *pythonruntime.CanonicalTarget `json:"previous_target,omitempty"`
	IsDir          bool                           `json:"is_dir,omitempty"`
	PartialFailure bool                           `json:"partial_failure,omitempty"`
}

// ReceiptRefusal records one refused or stopped admission check.
type ReceiptRefusal struct {
	OperationID string                        `json:"operation_id"`
	Family      pythonruntime.EffectFamily    `json:"family"`
	Operation   string                        `json:"operation"`
	Target      pythonruntime.CanonicalTarget `json:"target"`
	Decision    pythonruntime.DecisionKind    `json:"decision"`
	StopCode    policycode.Code        `json:"stop_code,omitempty"`
	Reason      string                        `json:"reason,omitempty"`
}

// ReceiptNetworkRequest records one host-mediated HTTP request with a screened origin.
type ReceiptNetworkRequest struct {
	OperationID    string `json:"operation_id"`
	Method         string `json:"method"`
	Origin         string `json:"origin,omitempty"`
	Status         int    `json:"status,omitempty"`
	PartialFailure bool   `json:"partial_failure,omitempty"`
}

// ReceiptInput supplies the observed execution, read, publication, admission,
// and HTTP records used to construct a bounded, screened PythonReceipt.
type ReceiptInput struct {
	Execution    ExecutionRecord
	Reads        []pythondocuments.DocumentReadRecord
	Publications []pythondocuments.PublicationRecord
	Admissions   []pythonadmission.AdmissionRecord
	HTTPRecords  []pythonadmission.HTTPRecord
}

// BuildReceipt constructs one bounded, secret-screened PythonReceipt from the
// settled execution's observed evidence.
func BuildReceipt(in ReceiptInput, screener SecretScreener) PythonReceipt {
	scr := effectiveScreener(screener)
	exec := in.Execution
	var stopCopy *ReceiptStop
	if exec.Stop != nil {
		reason, _ := ScreenText(scr, exec.Stop.Reason)
		var at *time.Time
		if !exec.Stop.LatchedAt.IsZero() {
			t := exec.Stop.LatchedAt.UTC()
			at = &t
		}
		stopCopy = &ReceiptStop{
			Code:   exec.Stop.Code,
			Reason: reason,
			At:     at,
		}
	}

	receipt := PythonReceipt{
		ExecutionID:     exec.ExecutionID,
		CallID:          exec.CallID,
		SessionID:       exec.SessionID,
		CheckoutID:      exec.CheckoutID,
		Actor:           exec.Actor,
		View:            exec.View,
		Surface:         exec.Surface,
		RuntimeImageID:  exec.RuntimeImageID,
		CleanCompletion: exec.CleanCompletion,
		ExitCode:        exec.ExitCode,
		Stop:            stopCopy,
		StartedAt:       exec.StartedAt.UTC(),
		CompletedAt:     exec.CompletedAt.UTC(),
	}

	receipt.Reads, receipt.ReadsOmitted = buildReceiptReads(in.Reads, scr)
	receipt.Changes, receipt.ChangesOmitted,
		receipt.Conflicts, receipt.ConflictsOmitted,
		receipt.FailedAttempts, receipt.FailedAttemptsOmitted = buildReceiptPublications(in.Publications, scr)
	receipt.Refusals, receipt.RefusalsOmitted = buildReceiptRefusals(in.Admissions, scr)
	receipt.Network, receipt.NetworkOmitted = buildReceiptNetwork(in.HTTPRecords, scr)
	return receipt
}

// MarshalReceipt encodes receipt to canonical JSON and computes its
// deterministic 64-hex SHA-256 revision digest.
func MarshalReceipt(receipt PythonReceipt) ([]byte, string, error) {
	payload, err := json.Marshal(receipt)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(payload)
	return payload, hex.EncodeToString(sum[:]), nil
}

func screenCanonicalTarget(scr SecretScreener, t pythonruntime.CanonicalTarget) pythonruntime.CanonicalTarget {
	t.RootID, _ = ScreenText(scr, t.RootID)
	t.RelPath, _ = ScreenText(scr, t.RelPath)
	t.Branch, _ = ScreenText(scr, t.Branch)
	t.DocumentID, _ = ScreenText(scr, t.DocumentID)
	t.EntryID, _ = ScreenText(scr, t.EntryID)
	return t
}

func screenCanonicalTargetPtr(scr SecretScreener, t *pythonruntime.CanonicalTarget) *pythonruntime.CanonicalTarget {
	if t == nil {
		return nil
	}
	cp := screenCanonicalTarget(scr, *t)
	return &cp
}

func buildReceiptReads(records []pythondocuments.DocumentReadRecord, scr SecretScreener) ([]ReceiptRead, int) {
	type readKey struct {
		rootID   string
		relPath  string
		branch   string
		revision string
	}
	var reads []ReceiptRead
	byKey := make(map[readKey]int)
	omittedKeys := make(map[readKey]struct{})

	for _, rec := range records {
		if rec.BytesDeliveredToGuest <= 0 {
			continue
		}
		if rec.Target.Namespace != pythonruntime.NamespaceWorkspace {
			continue
		}
		// Deduplicate on the unscreened canonical identity before screening
		// display fields so distinct files whose screened names coincide keep
		// separate entries and counts.
		canon := pythondocuments.CanonicalKeyOf(rec.Target)
		rev := rec.Revision.Identity()
		key := readKey{
			rootID:   canon.RootID,
			relPath:  canon.RelPath,
			branch:   canon.Branch,
			revision: rev,
		}
		if idx, exists := byKey[key]; exists {
			reads[idx].BytesDelivered += rec.BytesDeliveredToGuest
			if rec.UnsavedDraft {
				reads[idx].UnsavedDraft = true
			}
			continue
		}
		if len(reads) >= MaxReceiptEntries {
			omittedKeys[key] = struct{}{}
			continue
		}
		byKey[key] = len(reads)
		screenedRev, _ := ScreenText(scr, rev)
		reads = append(reads, ReceiptRead{
			Target:         screenCanonicalTarget(scr, rec.Target),
			Revision:       screenedRev,
			BytesDelivered: rec.BytesDeliveredToGuest,
			UnsavedDraft:   rec.UnsavedDraft,
		})
	}
	return reads, len(omittedKeys)
}

func buildReceiptPublications(pubs []pythondocuments.PublicationRecord, scr SecretScreener) (
	changes []ReceiptChange, changesOmitted int,
	conflicts []ReceiptConflict, conflictsOmitted int,
	failed []ReceiptFailedAttempt, failedOmitted int,
) {
	for _, pub := range pubs {
		switch {
		case pub.Conflict != nil:
			if len(conflicts) >= MaxReceiptEntries {
				conflictsOmitted++
				continue
			}
			expectedRev, _ := ScreenText(scr, pub.Conflict.ExpectedRevision)
			actualRev, _ := ScreenText(scr, pub.Conflict.ActualRevision)
			conflicts = append(conflicts, ReceiptConflict{
				OperationID:      pub.OperationID,
				Operation:        pub.Operation,
				Target:           screenCanonicalTarget(scr, pub.Conflict.Target),
				ExpectedRevision: expectedRev,
				ActualRevision:   actualRev,
				StopCode:         policycode.CommandRevisionConflict,
			})
		case PublicationLanded(pub):
			if len(changes) >= MaxReceiptEntries {
				changesOmitted++
				continue
			}
			baseRev, _ := ScreenText(scr, pub.BaseRevision.Identity())
			committedRev, _ := ScreenText(scr, pub.CommittedRevision.Identity())
			changes = append(changes, ReceiptChange{
				OperationID:       pub.OperationID,
				Operation:         pub.Operation,
				Target:            screenCanonicalTarget(scr, pub.Target),
				PreviousTarget:    screenCanonicalTargetPtr(scr, pub.PreviousTarget),
				IsDir:             pub.IsDir,
				BaseRevision:      baseRev,
				CommittedRevision: committedRev,
				BytesWritten:      pub.BytesWritten,
			})
		default:
			if len(failed) >= MaxReceiptEntries {
				failedOmitted++
				continue
			}
			failed = append(failed, ReceiptFailedAttempt{
				OperationID:    pub.OperationID,
				Operation:      pub.Operation,
				Target:         screenCanonicalTarget(scr, pub.Target),
				PreviousTarget: screenCanonicalTargetPtr(scr, pub.PreviousTarget),
				IsDir:          pub.IsDir,
				PartialFailure: pub.PartialFailure,
			})
		}
	}
	return changes, changesOmitted, conflicts, conflictsOmitted, failed, failedOmitted
}

func buildReceiptRefusals(admissions []pythonadmission.AdmissionRecord, scr SecretScreener) ([]ReceiptRefusal, int) {
	var refusals []ReceiptRefusal
	omitted := 0
	for _, adm := range admissions {
		if adm.Decision != pythonruntime.DecisionDeny && adm.Decision != pythonruntime.DecisionStop {
			continue
		}
		if len(refusals) >= MaxReceiptEntries {
			omitted++
			continue
		}
		screened, _ := ScreenAdmissionRecord(scr, adm)
		target := screened.AuthoritativeTarget
		if target.Namespace == "" && target.RelPath == "" && target.RootID == "" {
			target = screened.Target
		}
		refusals = append(refusals, ReceiptRefusal{
			OperationID: screened.OperationID,
			Family:      screened.Family,
			Operation:   screened.Operation,
			Target:      screenCanonicalTarget(scr, target),
			Decision:    screened.Decision,
			StopCode:    screened.StopCode,
			Reason:      screened.Reason,
		})
	}
	return refusals, omitted
}

func buildReceiptNetwork(records []pythonadmission.HTTPRecord, scr SecretScreener) ([]ReceiptNetworkRequest, int) {
	var network []ReceiptNetworkRequest
	omitted := 0
	for _, rec := range records {
		if len(network) >= MaxReceiptEntries {
			omitted++
			continue
		}
		origin := screenedHTTPOrigin(scr, rec)
		network = append(network, ReceiptNetworkRequest{
			OperationID:    rec.OperationID,
			Method:         strings.ToUpper(strings.TrimSpace(rec.Method)),
			Origin:         origin,
			Status:         rec.Status,
			PartialFailure: rec.PartialFailure,
		})
	}
	return network, omitted
}

func screenedHTTPOrigin(scr SecretScreener, rec pythonadmission.HTTPRecord) string {
	raw := strings.TrimSpace(rec.FinalURL)
	if raw == "" {
		raw = strings.TrimSpace(rec.URL)
	}
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return ""
	}
	origin := scheme + "://" + u.Host
	screened, _ := ScreenText(scr, origin)
	return screened
}
