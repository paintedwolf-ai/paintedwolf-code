package findings

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// DigestFindings is how many of a chat's newest findings its digest holds.
const DigestFindings = 20

// Digest is a chat's newest findings with who shared each and what each worker
// it is addressed to has seen of it.
func (s *SQLStore) Digest(ctx context.Context, rootSession string) (api.FindingsDigest, error) {
	if s == nil || s.queries == nil {
		return api.FindingsDigest{}, fmt.Errorf("findings store not configured")
	}
	rootSession = strings.TrimSpace(rootSession)
	// The revision loads first, so a change while this runs is fetched again.
	revision, err := s.queries.FindingsRevision(ctx, rootSession)
	if err != nil {
		return api.FindingsDigest{}, err
	}
	after, err := s.queries.NewestFindingsAfter(ctx, db.NewestFindingsAfterParams{SessionID: rootSession, Limit: DigestFindings})
	if err != nil {
		return api.FindingsDigest{}, err
	}
	rows, err := s.Shared(ctx, SharedQuery{RootSession: rootSession, After: after, WithBody: true})
	if err != nil {
		return api.FindingsDigest{}, err
	}
	addressees, err := s.queries.ListFindingAddressees(ctx, db.ListFindingAddresseesParams{SessionID: rootSession, AfterID: after})
	if err != nil {
		return api.FindingsDigest{}, err
	}
	readers := map[int64][]api.FindingReader{}
	for _, a := range addressees {
		readers[a.FindingID] = append(readers[a.FindingID], api.FindingReader{WorkerID: a.WorkerID, ReadState: a.ReadState, ReadAt: a.ReadAt})
	}
	digest := api.FindingsDigest{Findings: make([]api.Finding, 0, len(rows)), Revision: uint64(revision)}
	for _, row := range rows {
		finding := ToWire(row)
		finding.Readers = readers[row.ID]
		digest.Findings = append(digest.Findings, finding)
	}
	return digest, nil
}

// ToWire maps a finding to the API shape, without its readers.
func ToWire(f Shared) api.Finding {
	ts := ""
	if !f.TS.IsZero() {
		ts = f.TS.UTC().Format(time.RFC3339)
	}
	return api.Finding{
		ID: f.ID, Body: f.Body, HasBody: f.HasBody, WorkerID: f.WorkerID, WorkerName: f.WorkerName,
		Summary: f.Summary, Ref: f.Ref, RecordedAt: ts,
	}
}
