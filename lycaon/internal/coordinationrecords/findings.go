package coordinationrecords

import (
	"context"
	"sort"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

func (d Deps) readSharedFindings(ctx context.Context, req recordrelations.Request) ([]recordrelations.SharedFindingsRow, []recordrelations.Incomplete, error) {
	rootSession := d.effectiveRootSession()
	if rootSession == "" {
		return nil, nil, nil
	}
	items, err := d.Findings.List(ctx, rootSession, 0)
	if err != nil {
		return nil, nil, err
	}
	filterSeq, hasSeq := req.Equal["seq"].(int64)
	filterID, hasID := req.Equal["finding_id"].(string)
	out := make([]recordrelations.SharedFindingsRow, 0, len(items))
	for _, f := range items {
		fid := findings.FormatFindingID(rootSession, f.ID)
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
	return out, nil, nil
}
