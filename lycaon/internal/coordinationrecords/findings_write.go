package coordinationrecords

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

const findingRefMaxBytes = 512

// GroundingMode is the configured summary-grounding mode for shared findings.
type GroundingMode string

const (
	GroundingOff   GroundingMode = "off"
	GroundingWarn  GroundingMode = "warn"
	GroundingBlock GroundingMode = "block"
)

// FindingsSettlementConfig wires the R121 validation, grounding, and atomic
// SQLite batch persistence hooks for staged shared_findings INSERT requests.
type FindingsSettlementConfig struct {
	ReceiptID     string
	ProjectID     string
	RootSessionID string
	WorkerID      string
	Mode          GroundingMode
	// ObservedRef is required in every grounding mode, including off.
	ObservedRef func(ctx context.Context, ref string) bool
	// AuditFinding is required whenever Mode != GroundingOff. Any non-nil error
	// (including an escalated circuit-breaker refusal in warn mode) refuses the commit.
	AuditFinding func(ctx context.Context, summary, ref string) error
	// Applier atomically persists findings, durable outbox entries, and the
	// receipt in one transaction.
	Applier findings.BatchApplier
	// AfterCommit optionally wakes durable outbox delivery after Apply commits.
	AfterCommit func(ctx context.Context) error
}

type auditFlight struct {
	done chan struct{}
	err  error
}

// FindingsSettlement validates and applies shared_findings HostRequests at
// commit boundaries under R121.
type FindingsSettlement struct {
	cfg       FindingsSettlementConfig
	mu        sync.Mutex
	commitSeq int
	flights   map[string]*auditFlight
	Statuses  []findings.BatchRowStatus
}

// NewFindingsSettlement constructs a settlement handler for one invocation.
func NewFindingsSettlement(cfg FindingsSettlementConfig) *FindingsSettlement {
	return &FindingsSettlement{
		cfg:     cfg,
		flights: map[string]*auditFlight{},
	}
}

func parseFindingRequest(ordinal int, req shell.HostRequest) (findings.BatchRowInput, error) {
	table := shell.FoldIdentifier(req.Table)
	for _, col := range req.Columns {
		c := shell.FoldIdentifier(strings.TrimSpace(col))
		if shell.IsHostOwnedColumn(table, c) {
			return findings.BatchRowInput{}, &toolrejection.ToolReject{
				Code: policycode.ToolArgsInvalid,
				Data: map[string]any{"field": c, "reason": "host_sets_this_column"},
			}
		}
		if !shell.IsKnownWritableColumn(table, c) {
			return findings.BatchRowInput{}, &toolrejection.ToolReject{
				Code: policycode.ToolArgsInvalid,
				Data: map[string]any{"field": c, "reason": "unknown_column"},
			}
		}
	}

	rawSummary, hasSummary := payloadValue(req.Payload, "summary")
	if !hasSummary || rawSummary == nil {
		return findings.BatchRowInput{}, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{"field": "summary", "reason": "summary_required"},
		}
	}
	summary, ok := rawSummary.(string)
	if !ok {
		return findings.BatchRowInput{}, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{"field": "summary", "reason": "summary_must_be_text"},
		}
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return findings.BatchRowInput{}, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{"field": "summary", "reason": "summary_required"},
		}
	}
	if n := utf8.RuneCountInString(summary); n > findings.SummaryMaxChars {
		return findings.BatchRowInput{}, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{"field": "summary", "reason": "summary_exceeds_320_characters", "maximum": findings.SummaryMaxChars, "actual": n, "unit": "characters"},
		}
	}

	var body string
	if rawBody, hasBody := payloadValue(req.Payload, "body"); hasBody && rawBody != nil {
		s, ok := rawBody.(string)
		if !ok {
			return findings.BatchRowInput{}, &toolrejection.ToolReject{
				Code: policycode.ToolArgsInvalid,
				Data: map[string]any{"field": "body", "reason": "body_must_be_text"},
			}
		}
		body = s
	}
	if len(body) > findings.BodyMaxBytes {
		return findings.BatchRowInput{}, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{"field": "body", "reason": "body_exceeds_8192_bytes", "maximum": findings.BodyMaxBytes, "actual": len(body), "unit": "bytes"},
		}
	}

	rawRef, hasRef := payloadValue(req.Payload, "ref")
	var ref string
	if hasRef && rawRef != nil {
		s, ok := rawRef.(string)
		if !ok {
			return findings.BatchRowInput{}, &toolrejection.ToolReject{
				Code: policycode.ToolArgsInvalid,
				Data: map[string]any{"field": "ref", "reason": "ref_must_be_text"},
			}
		}
		ref = strings.TrimSpace(s)
	}
	if len(ref) > findingRefMaxBytes {
		return findings.BatchRowInput{}, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{"field": "ref", "reason": "ref_exceeds_512_bytes", "maximum": findingRefMaxBytes, "actual": len(ref), "unit": "bytes"},
		}
	}
	if ref == "" {
		return findings.BatchRowInput{}, &toolrejection.ToolReject{
			Code: policycode.FindingUngrounded,
			Data: map[string]any{"reason": "reference_required"},
		}
	}
	return findings.BatchRowInput{Ordinal: ordinal, Summary: summary, Body: body, Ref: ref}, nil
}

func payloadValue(payload map[string]any, col string) (any, bool) {
	target := shell.FoldIdentifier(col)
	for k, v := range payload {
		if shell.FoldIdentifier(k) == target {
			return v, true
		}
	}
	return nil, false
}

// Validate validates every shared_findings request in reqs as one atomic commit
// batch. ObservedRef and AuditFinding (when enabled) are mandatory and fail
// closed when unavailable. Audit accounting runs strictly once per attempted
// row across concurrent revalidation and distinct commits.
func (fs *FindingsSettlement) Validate(ctx context.Context, reqs []shell.HostRequest) error {
	var parsed []findings.BatchRowInput
	for i, req := range reqs {
		if shell.FoldIdentifier(req.Table) != "shared_findings" {
			continue
		}
		row, err := parseFindingRequest(i, req)
		if err != nil {
			return err
		}
		parsed = append(parsed, row)
	}
	if len(parsed) == 0 {
		return nil
	}
	if fs.cfg.ObservedRef == nil {
		return fmt.Errorf("shared_findings observed-ref verifier unavailable")
	}
	if fs.cfg.Mode != GroundingOff && fs.cfg.AuditFinding == nil {
		return fmt.Errorf("shared_findings grounding auditor unavailable for mode %q", fs.cfg.Mode)
	}

	fs.mu.Lock()
	commitSeq := fs.commitSeq
	fs.mu.Unlock()

	for _, row := range parsed {
		// Observed ref is enforced in EVERY grounding mode, including off.
		if !fs.cfg.ObservedRef(ctx, row.Ref) {
			return &toolrejection.ToolReject{
				Code: policycode.FindingUngrounded,
				Data: map[string]any{"reason": "reference_unobserved", "ref": row.Ref},
			}
		}
		if fs.cfg.Mode != GroundingOff {
			if err := fs.auditOnce(ctx, commitSeq, row); err != nil {
				// Honor both block-mode refusals and warn-mode escalated breaker refusals.
				return err
			}
		}
	}
	return nil
}

// auditOnce guarantees AuditFinding runs at most once per (receipt, commitSeq,
// ordinal, content) even when multiple goroutines revalidate the same commit concurrently.
func (fs *FindingsSettlement) auditOnce(ctx context.Context, commitSeq int, row findings.BatchRowInput) error {
	content := sha256.Sum256(fmt.Appendf(nil, "%q %q %q", row.Summary, row.Body, row.Ref))
	key := fmt.Sprintf("%s:%d:%d:%x", fs.cfg.ReceiptID, commitSeq, row.Ordinal, content)
	fs.mu.Lock()
	if existing, ok := fs.flights[key]; ok {
		fs.mu.Unlock()
		<-existing.done
		return existing.err
	}
	flight := &auditFlight{done: make(chan struct{})}
	fs.flights[key] = flight
	fs.mu.Unlock()

	flight.err = fs.cfg.AuditFinding(ctx, row.Summary, row.Ref)
	close(flight.done)
	return flight.err
}

// Apply atomically persists every validated shared_findings row, its durable
// event_outbox entries, and its receipt in ONE SQLite transaction, then wakes
// outbox delivery if configured.
func (fs *FindingsSettlement) Apply(ctx context.Context, reqs []shell.HostRequest) error {
	var rows []findings.BatchRowInput
	for i, req := range reqs {
		if shell.FoldIdentifier(req.Table) != "shared_findings" {
			continue
		}
		row, err := parseFindingRequest(i, req)
		if err != nil {
			return err
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	if fs.cfg.Applier == nil {
		return fmt.Errorf("findings batch applier unavailable")
	}
	fs.mu.Lock()
	commitSeq := fs.commitSeq
	fs.mu.Unlock()

	receiptID := fs.cfg.ReceiptID
	if commitSeq > 0 {
		receiptID = fmt.Sprintf("%s:c%d", fs.cfg.ReceiptID, commitSeq)
	}
	res, err := fs.cfg.Applier.ApplyBatchTx(ctx, findings.BatchApplyRequest{
		ReceiptID:     receiptID,
		ProjectID:     fs.cfg.ProjectID,
		RootSessionID: fs.cfg.RootSessionID,
		WorkerID:      fs.cfg.WorkerID,
		Rows:          rows,
	})
	if err != nil {
		return err
	}
	fs.mu.Lock()
	fs.commitSeq++
	fs.Statuses = append(fs.Statuses, res.Rows...)
	fs.mu.Unlock()
	if fs.cfg.AfterCommit != nil {
		return fs.cfg.AfterCommit(ctx)
	}
	return nil
}
