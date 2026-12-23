package portablepython

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/filelock"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// CommitKind classifies a settlement receipt's commit shape.
type CommitKind string

const (
	CommitKindRootOnly CommitKind = "root_only"
	CommitKindFileOnly CommitKind = "file_only"
	CommitKindMixed    CommitKind = "mixed"
)

// SettlementScope binds a durable settlement receipt to the exact project,
// session, and authorized target roots of the originating invocation.
type SettlementScope struct {
	ProjectID string   `json:"project_id,omitempty"`
	SessionID string   `json:"session_id,omitempty"`
	Targets   []string `json:"targets,omitempty"`
}

// Normalized returns a copy of s with sorted, deduplicated targets.
func (s SettlementScope) Normalized() SettlementScope {
	out := SettlementScope{
		ProjectID: strings.TrimSpace(s.ProjectID),
		SessionID: strings.TrimSpace(s.SessionID),
	}
	if len(s.Targets) > 0 {
		out.Targets = slices.Clone(s.Targets)
		slices.Sort(out.Targets)
		out.Targets = slices.Compact(out.Targets)
	}
	return out
}

// VerifyReplay ensures caller is authorized to replay a receipt recorded under s.
func (s SettlementScope) VerifyReplay(caller SettlementScope) error {
	rec := s.Normalized()
	cur := caller.Normalized()
	if rec.ProjectID != cur.ProjectID {
		return fmt.Errorf("settlement scope project mismatch: receipt=%q caller=%q", rec.ProjectID, cur.ProjectID)
	}
	if rec.SessionID != cur.SessionID {
		return fmt.Errorf("settlement scope session mismatch: receipt=%q caller=%q", rec.SessionID, cur.SessionID)
	}
	if len(rec.Targets) > 0 {
		allowed := make(map[string]bool, len(cur.Targets))
		for _, t := range cur.Targets {
			allowed[t] = true
		}
		for _, t := range rec.Targets {
			if !allowed[t] {
				return fmt.Errorf("settlement scope target %q is not authorized for replay", t)
			}
		}
	}
	return nil
}

// PlannedRoot records a preflighted root in the durable intent written before
// any destination database is mutated, enabling exact reconciliation on crash.
type PlannedRoot struct {
	Root            string   `json:"root"`
	OperationID     string   `json:"operation_id"`
	PriorGeneration int64    `json:"prior_generation"`
	Objects         []string `json:"objects,omitempty"`
	Destructive     bool     `json:"destructive,omitempty"`
	Digest          string   `json:"digest,omitempty"`
}

// OverlayOutboxPayload is the durable JSON body stored in main.howl_outbox
// (for mixed commits) or on SettlementDecision (for file-only commits).
type OverlayOutboxPayload struct {
	ExecutionID string                               `json:"execution_id"`
	Root        string                               `json:"root,omitempty"`
	Generation  int64                                `json:"generation,omitempty"`
	Mutations   []pythondocuments.StagedFileMutation `json:"mutations"`
}

// SettlementDecision is the durable receipt of one invocation's settlement
// outcome so retries and restarts read the decision instead of replaying.
type SettlementDecision struct {
	ExecutionID          string                               `json:"execution_id"`
	Scope                SettlementScope                      `json:"scope,omitempty"`
	Kind                 CommitKind                           `json:"kind"`
	Decision             DatabaseOutcome                      `json:"decision"`
	Code                 policycode.Code                      `json:"code,omitzero"`
	Reason               string                               `json:"reason,omitempty"`
	Objects              []string                             `json:"objects,omitempty"`
	DiscardedStatements  int                                  `json:"discarded_statements,omitempty"`
	PlannedRoots         []PlannedRoot                        `json:"planned_roots,omitempty"`
	RootOutcomes         []DatabaseRootOutcome                `json:"root_outcomes,omitempty"`
	OverlayPending       bool                                 `json:"overlay_pending,omitempty"`
	OutboxRoot           string                               `json:"outbox_root,omitempty"`
	OutboxID             string                               `json:"outbox_id,omitempty"`
	OutboxCleanupPending bool                                 `json:"outbox_cleanup_pending,omitempty"`
	OverlayMutations     []pythondocuments.StagedFileMutation `json:"overlay_mutations,omitempty"`
	// AppliedMutations holds each finished step's committed revision by
	// operation ID. FileRevisions holds what the next step on a target expects.
	AppliedMutations map[string]string                           `json:"applied_mutations,omitempty"`
	FileRevisions    map[string]pythondocuments.DocumentRevision `json:"file_revisions,omitempty"`
	RestoreAvailable bool                                        `json:"restore_available,omitempty"`
	FileReport       *pythonruntime.SettlementReport             `json:"file_report,omitempty"`
	CommittedSteps   []string                                    `json:"committed_steps,omitempty"`
}

// Clone returns a deep copy of d so callers and store snapshots never share
// mutable slices, maps, or nested pointers.
func (d SettlementDecision) Clone() SettlementDecision {
	out := d
	out.Scope = SettlementScope{
		ProjectID: d.Scope.ProjectID,
		SessionID: d.Scope.SessionID,
		Targets:   slices.Clone(d.Scope.Targets),
	}
	out.Objects = slices.Clone(d.Objects)
	if d.PlannedRoots != nil {
		out.PlannedRoots = make([]PlannedRoot, len(d.PlannedRoots))
		for i, r := range d.PlannedRoots {
			r.Objects = slices.Clone(r.Objects)
			out.PlannedRoots[i] = r
		}
	}
	if d.RootOutcomes != nil {
		out.RootOutcomes = make([]DatabaseRootOutcome, len(d.RootOutcomes))
		for i, r := range d.RootOutcomes {
			r.Objects = slices.Clone(r.Objects)
			out.RootOutcomes[i] = r
		}
	}
	if d.OverlayMutations != nil {
		out.OverlayMutations = make([]pythondocuments.StagedFileMutation, len(d.OverlayMutations))
		for i, m := range d.OverlayMutations {
			if m.Source != nil {
				src := *m.Source
				m.Source = &src
			}
			if m.SourceBaseRevision != nil {
				rev := *m.SourceBaseRevision
				m.SourceBaseRevision = &rev
			}
			m.Data = slices.Clone(m.Data)
			if m.AccessTime != nil {
				at := *m.AccessTime
				m.AccessTime = &at
			}
			if m.ModifyTime != nil {
				mt := *m.ModifyTime
				m.ModifyTime = &mt
			}
			if m.WriteOriginFrame != nil {
				wf := *m.WriteOriginFrame
				m.WriteOriginFrame = &wf
			}
			if m.FlushCloseFrame != nil {
				ff := *m.FlushCloseFrame
				m.FlushCloseFrame = &ff
			}
			out.OverlayMutations[i] = m
		}
	}
	out.AppliedMutations = maps.Clone(d.AppliedMutations)
	out.FileRevisions = maps.Clone(d.FileRevisions)
	out.FileReport = cloneSettlementReport(d.FileReport)
	out.CommittedSteps = slices.Clone(d.CommittedSteps)
	return out
}

func cloneSettlementReport(r *pythonruntime.SettlementReport) *pythonruntime.SettlementReport {
	if r == nil {
		return nil
	}
	out := *r
	if r.Published != nil {
		out.Published = make([]pythonruntime.PublishedChange, len(r.Published))
		for i, p := range r.Published {
			if p.PreviousTarget != nil {
				prev := *p.PreviousTarget
				p.PreviousTarget = &prev
			}
			out.Published[i] = p
		}
	}
	out.Discarded = slices.Clone(r.Discarded)
	out.Conflicts = slices.Clone(r.Conflicts)
	return &out
}

func cloneOperationRecord(rec pythondocuments.OperationRecord) pythondocuments.OperationRecord {
	if rec.Result.Conflict != nil {
		c := *rec.Result.Conflict
		rec.Result.Conflict = &c
	}
	return rec
}

// ToDatabaseSettlement projects a durable SettlementDecision onto the
// ToolResponse's DatabaseSettlement surface.
func (d SettlementDecision) ToDatabaseSettlement() *DatabaseSettlement {
	return &DatabaseSettlement{
		Outcome:             d.Decision,
		ExecutionID:         d.ExecutionID,
		Roots:               len(d.RootOutcomes),
		DiscardedStatements: d.DiscardedStatements,
		RootOutcomes:        append([]DatabaseRootOutcome(nil), d.RootOutcomes...),
		OverlayPending:      d.OverlayPending,
		RestoreAvailable:    d.RestoreAvailable,
		Code:                d.Code,
		Reason:              d.Reason,
		Objects:             append([]string(nil), d.Objects...),
		CommittedSteps:      append([]string(nil), d.CommittedSteps...),
	}
}

func stagedFileEffectsFromMutations(mutations []pythondocuments.StagedFileMutation) []shell.StagedFileEffect {
	if len(mutations) == 0 {
		return nil
	}
	out := make([]shell.StagedFileEffect, 0, len(mutations))
	for _, m := range mutations {
		// The times themselves stay out: a repeated run may set the current time,
		// and one approval must still cover it.
		eff := shell.StagedFileEffect{
			Op:               m.Operation,
			RootID:           m.Target.RootID,
			Path:             m.Target.RelPath,
			Content:          m.Data,
			ExpectedRevision: fmt.Sprintf("%t:%s:%s", m.BaseRevision.Absent, m.BaseRevision.DiskSHA256, m.BaseRevision.DocumentRevision),
		}
		if m.Source != nil {
			eff.OldPath = m.Source.RelPath
		}
		out = append(out, eff)
	}
	return out
}

func copyReviewRecord(r shell.StagedReviewRecord) *shell.StagedReviewRecord {
	if r.Digest == "" {
		return nil
	}
	cp := r
	return &cp
}

func rootOperationID(execID, rootName string, total int) string {
	if total > 1 {
		return execID + ":" + rootName
	}
	return execID
}

type inflightSlot struct {
	ch   chan struct{}
	refs int
}

// SettlementReceiptStore persists durable SettlementDecisions atomically via
// fseffect and serializes concurrent executions sharing an ExecutionID.
type SettlementReceiptStore struct {
	mu               sync.Mutex
	dir              string
	inMem            map[string]SettlementDecision
	ops              map[string]pythondocuments.OperationRecord
	inflight         map[string]*inflightSlot
	OnLockContention func(executionID string)
	BeforeSave       func(decision SettlementDecision) error
}

// NewSettlementReceiptStore opens or creates a disk-backed receipt store at
// dir, or an in-memory store when dir is empty.
func NewSettlementReceiptStore(dir string) (*SettlementReceiptStore, error) {
	dir = strings.TrimSpace(dir)
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create settlement receipt dir: %w", err)
		}
	}
	return &SettlementReceiptStore{
		dir:      dir,
		inMem:    make(map[string]SettlementDecision),
		ops:      make(map[string]pythondocuments.OperationRecord),
		inflight: make(map[string]*inflightSlot),
	}, nil
}

func hashKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (s *SettlementReceiptStore) acquireFileLock(ctx context.Context, executionID string) (func(), error) {
	if s.dir == "" {
		return func() {}, nil
	}
	lockPath := filepath.Join(s.dir, ".locks", hashKey(executionID)+".lock")
	f, err := filelock.Open(lockPath)
	if err != nil {
		return nil, fmt.Errorf("open settlement lock file: %w", err)
	}
	for {
		locked, err := filelock.TryExclusive(f)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("acquire settlement file lock: %w", err)
		}
		if locked {
			return func() {
				_ = filelock.Unlock(f)
				_ = f.Close()
			}, nil
		}
		if s.OnLockContention != nil {
			s.OnLockContention(executionID)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Acquire serializes concurrent invocations with the same executionID across
// both goroutines and independent Service instances sharing s.dir.
func (s *SettlementReceiptStore) Acquire(ctx context.Context, executionID string) (func(), error) {
	if s == nil || executionID == "" {
		return func() {}, nil
	}
	s.mu.Lock()
	slot, ok := s.inflight[executionID]
	if !ok {
		slot = &inflightSlot{ch: make(chan struct{}, 1)}
		s.inflight[executionID] = slot
	}
	slot.refs++
	s.mu.Unlock()

	releaseSlot := func() {
		<-slot.ch
		s.mu.Lock()
		slot.refs--
		if slot.refs == 0 {
			delete(s.inflight, executionID)
		}
		s.mu.Unlock()
	}

	select {
	case slot.ch <- struct{}{}:
		releaseFile, err := s.acquireFileLock(ctx, executionID)
		if err != nil {
			releaseSlot()
			return nil, err
		}
		return func() {
			releaseFile()
			releaseSlot()
		}, nil
	case <-ctx.Done():
		s.mu.Lock()
		slot.refs--
		if slot.refs == 0 {
			delete(s.inflight, executionID)
		}
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *SettlementReceiptStore) pathFor(executionID string) (string, error) {
	if executionID == "" || strings.ContainsAny(executionID, "/\\\x00") || executionID == "." || executionID == ".." {
		return "", errors.New("invalid settlement execution id")
	}
	return filepath.Join(s.dir, executionID+".json"), nil
}

// Save atomically persists a SettlementDecision.
func (s *SettlementReceiptStore) Save(decision SettlementDecision) error {
	if s == nil {
		return errors.New("settlement receipt store is nil")
	}
	isolated := decision.Clone()
	isolated.Scope = isolated.Scope.Normalized()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.BeforeSave != nil {
		if err := s.BeforeSave(isolated.Clone()); err != nil {
			return err
		}
	}
	if s.dir == "" {
		s.inMem[isolated.ExecutionID] = isolated
		return nil
	}
	p, err := s.pathFor(isolated.ExecutionID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(isolated)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(p),
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
}

// Load reads a persisted SettlementDecision for executionID. Missing returns
// (nil, false, nil); unreadable or corrupt data returns a non-nil error.
func (s *SettlementReceiptStore) Load(executionID string) (*SettlementDecision, bool, error) {
	if s == nil || executionID == "" {
		return nil, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		d, ok := s.inMem[executionID]
		if !ok {
			return nil, false, nil
		}
		cloned := d.Clone()
		return &cloned, true, nil
	}
	p, err := s.pathFor(executionID)
	if err != nil {
		return nil, false, err
	}
	raw, err := os.ReadFile(p) // #nosec G304 -- path is validated under s.dir.
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read settlement receipt: %w", err)
	}
	var d SettlementDecision
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, false, fmt.Errorf("decode settlement receipt: %w", err)
	}
	if d.ExecutionID == "" || d.ExecutionID != executionID {
		return nil, false, fmt.Errorf("corrupt settlement receipt: execution id mismatch (%q != %q)", d.ExecutionID, executionID)
	}
	return &d, true, nil
}

// LoadOperation implements pythondocuments.OperationLedger, returning a
// previously recorded in-flight or committed operation bound to opID.
func (s *SettlementReceiptStore) LoadOperation(opID string) (pythondocuments.OperationRecord, bool, error) {
	if s == nil || opID == "" {
		return pythondocuments.OperationRecord{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		rec, ok := s.ops[opID]
		if !ok {
			return pythondocuments.OperationRecord{}, false, nil
		}
		return cloneOperationRecord(rec), true, nil
	}
	p := filepath.Join(s.dir, "ops", hashKey(opID)+".json")
	raw, err := os.ReadFile(p) // #nosec G304 -- path is hash-derived under s.dir.
	if errors.Is(err, os.ErrNotExist) {
		return pythondocuments.OperationRecord{}, false, nil
	}
	if err != nil {
		return pythondocuments.OperationRecord{}, false, fmt.Errorf("read operation ledger %q: %w", opID, err)
	}
	var rec pythondocuments.OperationRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return pythondocuments.OperationRecord{}, false, fmt.Errorf("decode operation ledger %q: %w", opID, err)
	}
	if rec.OperationID != opID {
		return pythondocuments.OperationRecord{}, false, fmt.Errorf("corrupt operation ledger %q: id mismatch %q", opID, rec.OperationID)
	}
	return rec, true, nil
}

// SaveOperation implements pythondocuments.OperationLedger, durably recording
// 2-phase pending intent or committed revision for rec.OperationID.
func (s *SettlementReceiptStore) SaveOperation(rec pythondocuments.OperationRecord) error {
	if s == nil || rec.OperationID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		s.ops[rec.OperationID] = cloneOperationRecord(rec)
		return nil
	}
	p := filepath.Join(s.dir, "ops", hashKey(rec.OperationID)+".json")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return fmt.Errorf("create operation ledger dir: %w", err)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(p),
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
}
