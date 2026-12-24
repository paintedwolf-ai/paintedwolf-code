package coordinationrecords

import (
	"context"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// FindingID formats the stable finding_id text key for a session finding sequence.
func FindingID(rootSession string, seq int64) string {
	return findings.FormatFindingID(rootSession, seq)
}

func (d Deps) readSharedFindings(ctx context.Context, req recordrelations.Request) ([]recordrelations.SharedFindingsRow, error) {
	rootSession := d.effectiveRootSession()
	if rootSession == "" {
		return nil, nil
	}
	query := findings.SharedQuery{RootSession: rootSession, WithBody: true}
	if d.IsWorker {
		query.ReaderSession = d.SessionID
	}
	seq, bySeq := req.Equal["seq"].(int64)
	if bySeq && seq < 1 {
		return nil, nil
	}
	query.Seq = seq
	rows, err := d.Findings.Shared(ctx, query)
	if err != nil {
		return nil, err
	}
	id, byID := req.Equal["finding_id"].(string)
	out := make([]recordrelations.SharedFindingsRow, 0, len(rows))
	for _, f := range rows {
		findingID := FindingID(rootSession, f.ID)
		if byID && findingID != id {
			continue
		}
		out = append(out, recordrelations.SharedFindingsRow{
			FindingId:    findingID,
			Seq:          f.ID,
			WorkerId:     strPtr(f.WorkerID),
			Summary:      f.Summary,
			HasBody:      boolInt64(f.HasBody),
			Body:         strPtr(f.Body),
			Ref:          f.Ref,
			Unread:       boolInt64(f.Read == findings.ReadStateUnread),
			ReadState:    strPtr(string(f.Read)),
			ReadAt:       strPtr(f.ReadAt),
			CreatedAt:    formatRFC3339(f.TS),
			RowUntrusted: true,
		})
	}
	return out, nil
}
