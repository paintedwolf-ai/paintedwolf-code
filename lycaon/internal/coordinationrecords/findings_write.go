package coordinationrecords

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/howl/shell"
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

// FindingWriteStatus reports whether a staged shared_findings row appended a
// new finding or matched an existing (worker_id, summary, ref) row.
type FindingWriteStatus struct {
	Ordinal   int
	FindingID string
	Seq       int64
	Status    string // "appended" | "unchanged"
}

// FindingOutboxEntry is a durable outbox record written in the same apply
// transaction as the appended finding and delivered at least once,
// deduplicated by FindingID.
type FindingOutboxEntry struct {
	FindingID string
	SessionID string
	WorkerID  string
	Seq       int64
	Summary   string
	Ref       string
	Delivered bool
}

// FindingOutbox stores pending delivery entries durably across crashes.
type FindingOutbox interface {
	Enqueue(ctx context.Context, entry FindingOutboxEntry) error
	Pending(ctx context.Context) ([]FindingOutboxEntry, error)
	MarkDelivered(ctx context.Context, findingID string) error
}

// MemoryFindingOutbox is an in-memory FindingOutbox suitable for tests and
// crash-after-commit recovery simulations.
type MemoryFindingOutbox struct {
	mu      sync.Mutex
	entries map[string]FindingOutboxEntry
	order   []string
}

func NewMemoryFindingOutbox() *MemoryFindingOutbox {
	return &MemoryFindingOutbox{entries: map[string]FindingOutboxEntry{}}
}

func (o *MemoryFindingOutbox) Enqueue(_ context.Context, entry FindingOutboxEntry) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, exists := o.entries[entry.FindingID]; !exists {
		o.order = append(o.order, entry.FindingID)
		o.entries[entry.FindingID] = entry
	}
	return nil
}

func (o *MemoryFindingOutbox) Pending(_ context.Context) ([]FindingOutboxEntry, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []FindingOutboxEntry
	for _, id := range o.order {
		if e := o.entries[id]; !e.Delivered {
			out = append(out, e)
		}
	}
	return out, nil
}

func (o *MemoryFindingOutbox) MarkDelivered(_ context.Context, findingID string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if e, ok := o.entries[findingID]; ok {
		e.Delivered = true
		o.entries[findingID] = e
	}
	return nil
}

// FindingsSettlementConfig wires the R121 validation, grounding, storage, and
// outbox delivery hooks for staged shared_findings INSERT requests.
type FindingsSettlementConfig struct {
	ReceiptID      string
	RootSessionID  string
	WorkerID       string
	Mode           GroundingMode
	ObservedRef    func(ctx context.Context, ref string) bool
	AuditFinding   func(ctx context.Context, summary, ref string) error
	Store          findings.Store
	Outbox         FindingOutbox
	Deliver        func(ctx context.Context, entry FindingOutboxEntry) error
	SkipPostCommit bool // for crash-after-commit tests before delivery runs
}

// FindingsSettlement validates and applies shared_findings HostRequests at
// commit boundaries under R121.
type FindingsSettlement struct {
	cfg      FindingsSettlementConfig
	mu       sync.Mutex
	audited  map[string]error
	Statuses []FindingWriteStatus
}

func NewFindingsSettlement(cfg FindingsSettlementConfig) *FindingsSettlement {
	return &FindingsSettlement{
		cfg:     cfg,
		audited: map[string]error{},
	}
}

type parsedFindingRow struct {
	ordinal int
	summary string
	body    string
	ref     string
}

var hostOwnedFindingColumns = map[string]bool{
	"finding_id": true,
	"seq":        true,
	"worker_id":  true,
	"created_at": true,
}

func parseFindingRequest(ordinal int, req shell.HostRequest) (parsedFindingRow, error) {
	for _, col := range req.Columns {
		c := strings.ToLower(strings.TrimSpace(col))
		if hostOwnedFindingColumns[c] {
			return parsedFindingRow{}, &toolrejection.ToolReject{
				Code: "COMMAND_DATABASE_HOST_OWNED",
				Data: map[string]any{"table": "shared_findings", "column": c},
			}
		}
		if c != "summary" && c != "body" && c != "ref" {
			return parsedFindingRow{}, &toolrejection.ToolReject{
				Code: "TOOL_ARGS_INVALID",
				Data: map[string]any{"field": c, "reason": "unknown_column"},
			}
		}
	}
	summary, _ := req.Payload["summary"].(string)
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return parsedFindingRow{}, &toolrejection.ToolReject{
			Code: "TOOL_ARGS_INVALID",
			Data: map[string]any{"field": "summary", "reason": "summary_required"},
		}
	}
	if n := utf8.RuneCountInString(summary); n > findings.SummaryMaxChars {
		return parsedFindingRow{}, &toolrejection.ToolReject{
			Code: "TOOL_ARGS_INVALID",
			Data: map[string]any{"field": "summary", "reason": "summary_exceeds_320_characters", "maximum": findings.SummaryMaxChars, "actual": n, "unit": "characters"},
		}
	}
	body, _ := req.Payload["body"].(string)
	if len(body) > findings.BodyMaxBytes {
		return parsedFindingRow{}, &toolrejection.ToolReject{
			Code: "TOOL_ARGS_INVALID",
			Data: map[string]any{"field": "body", "reason": "body_exceeds_8192_bytes", "maximum": findings.BodyMaxBytes, "actual": len(body), "unit": "bytes"},
		}
	}
	ref, _ := req.Payload["ref"].(string)
	ref = strings.TrimSpace(ref)
	if len(ref) > findingRefMaxBytes {
		return parsedFindingRow{}, &toolrejection.ToolReject{
			Code: "TOOL_ARGS_INVALID",
			Data: map[string]any{"field": "ref", "reason": "ref_exceeds_512_bytes", "maximum": findingRefMaxBytes, "actual": len(ref), "unit": "bytes"},
		}
	}
	if ref == "" {
		return parsedFindingRow{}, &toolrejection.ToolReject{
			Code: "FINDING_UNGROUNDED",
			Data: map[string]any{"reason": "reference_required"},
		}
	}
	return parsedFindingRow{ordinal: ordinal, summary: summary, body: body, ref: ref}, nil
}

// Validate validates every shared_findings request in reqs as one atomic commit
// batch. Any invalid row refuses the whole commit.
func (fs *FindingsSettlement) Validate(ctx context.Context, reqs []shell.HostRequest) error {
	for i, req := range reqs {
		if !strings.EqualFold(req.Table, "shared_findings") {
			continue
		}
		row, err := parseFindingRequest(i, req)
		if err != nil {
			return err
		}
		// Observed ref is enforced in EVERY grounding mode, including off.
		if fs.cfg.ObservedRef != nil && !fs.cfg.ObservedRef(ctx, row.ref) {
			return &toolrejection.ToolReject{
				Code: "FINDING_UNGROUNDED",
				Data: map[string]any{"reason": "reference_unobserved", "ref": row.ref},
			}
		}
		if fs.cfg.Mode != GroundingOff && fs.cfg.AuditFinding != nil {
			key := fmt.Sprintf("%s:%d", fs.cfg.ReceiptID, row.ordinal)
			fs.mu.Lock()
			cachedErr, seen := fs.audited[key]
			fs.mu.Unlock()
			if !seen {
				cachedErr = fs.cfg.AuditFinding(ctx, row.summary, row.ref)
				fs.mu.Lock()
				fs.audited[key] = cachedErr
				fs.mu.Unlock()
			}
			if cachedErr != nil && fs.cfg.Mode == GroundingBlock {
				return cachedErr
			}
		}
	}
	return nil
}

// Apply persists every validated shared_findings row, enqueues its durable
// outbox entry, and delivers pending outbox entries unless SkipPostCommit is set.
func (fs *FindingsSettlement) Apply(ctx context.Context, reqs []shell.HostRequest) error {
	if fs.cfg.Store == nil {
		return fmt.Errorf("findings store unavailable")
	}
	rootSession := strings.TrimSpace(fs.cfg.RootSessionID)
	if rootSession == "" {
		return fmt.Errorf("findings root session required")
	}
	workerID := strings.TrimSpace(fs.cfg.WorkerID)
	if workerID == "" {
		workerID = "coordinator"
	}
	var batchStatuses []FindingWriteStatus
	for i, req := range reqs {
		if !strings.EqualFold(req.Table, "shared_findings") {
			continue
		}
		row, err := parseFindingRequest(i, req)
		if err != nil {
			return err
		}
		appended, err := fs.cfg.Store.Append(ctx, rootSession, workerID, row.summary, row.ref, row.body)
		if err != nil {
			return fmt.Errorf("store finding: %w", err)
		}
		status := "unchanged"
		var seq int64
		var fid string
		if appended {
			status = "appended"
			items, listErr := fs.cfg.Store.List(ctx, rootSession, 0)
			if listErr == nil {
				for j := len(items) - 1; j >= 0; j-- {
					if items[j].Agent == workerID && items[j].Summary == row.summary && items[j].Ref == row.ref {
						seq = items[j].ID
						break
					}
				}
			}
			fid = FindingID(rootSession, seq)
			if fs.cfg.Outbox != nil {
				if err := fs.cfg.Outbox.Enqueue(ctx, FindingOutboxEntry{
					FindingID: fid,
					SessionID: rootSession,
					WorkerID:  workerID,
					Seq:       seq,
					Summary:   row.summary,
					Ref:       row.ref,
				}); err != nil {
					return fmt.Errorf("enqueue finding outbox: %w", err)
				}
			}
		}
		batchStatuses = append(batchStatuses, FindingWriteStatus{
			Ordinal:   row.ordinal,
			FindingID: fid,
			Seq:       seq,
			Status:    status,
		})
	}
	fs.mu.Lock()
	fs.Statuses = append(fs.Statuses, batchStatuses...)
	fs.mu.Unlock()
	if fs.cfg.SkipPostCommit {
		return nil
	}
	return fs.DeliverPending(ctx)
}

// DeliverPending delivers every undelivered outbox entry at least once and
// marks it delivered, deduplicated by FindingID.
func (fs *FindingsSettlement) DeliverPending(ctx context.Context) error {
	if fs.cfg.Outbox == nil {
		return nil
	}
	pending, err := fs.cfg.Outbox.Pending(ctx)
	if err != nil {
		return err
	}
	for _, entry := range pending {
		if fs.cfg.Deliver != nil {
			if err := fs.cfg.Deliver(ctx, entry); err != nil {
				return err
			}
		} else {
			findings.NotifyAppendObservers(ctx, findings.AppendEvent{SessionID: entry.SessionID})
		}
		if err := fs.cfg.Outbox.MarkDelivered(ctx, entry.FindingID); err != nil {
			return err
		}
	}
	return nil
}
