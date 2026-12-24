package coordinationrecords

import (
	"context"
	"math"
	"sort"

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
	items, err := d.Findings.List(ctx, rootSession, math.MaxInt)
	if err != nil {
		return nil, err
	}
	filterSeq, hasSeq := req.Equal["seq"].(int64)
	filterID, hasID := req.Equal["finding_id"].(string)
	out := make([]recordrelations.SharedFindingsRow, 0, len(items))
	for _, f := range items {
		fid := FindingID(rootSession, f.ID)
		if hasSeq && f.ID != filterSeq {
			continue
		}
		if hasID && fid != filterID {
			continue
		}
		var body *string
		if f.Body != "" {
			body = strPtr(f.Body)
		}
		out = append(out, recordrelations.SharedFindingsRow{
			FindingId:    fid,
			Seq:          f.ID,
			Agent:        strPtr(f.Agent),
			Summary:      f.Summary,
			Body:         body,
			Ref:          f.Ref,
			CreatedAt:    formatRFC3339(f.TS),
			RowUntrusted: true,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}
