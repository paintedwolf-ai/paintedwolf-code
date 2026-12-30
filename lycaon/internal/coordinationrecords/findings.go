package coordinationrecords

import (
	"context"
<<<<<<< current
	"errors"
=======
	"math"
>>>>>>> source
	"sort"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

func (d Deps) readSharedFindings(ctx context.Context, req recordrelations.Request) ([]recordrelations.SharedFindingsRow, []recordrelations.Incomplete, error) {
	rootSession := d.effectiveRootSession()
	if rootSession == "" {
<<<<<<< current
		return nil, nil, nil
=======
		return nil, nil
	}
	items, err := d.Findings.List(ctx, rootSession, math.MaxInt)
	if err != nil {
		return nil, err
>>>>>>> source
	}
	filterSeq, hasSeq := req.Equal["seq"].(int64)
	filterID, hasID := req.Equal["finding_id"].(string)
	if hasSeq || hasID {
		targetSeq := filterSeq
		if hasID {
			parsedSeq, ok := findings.ParseFindingID(rootSession, filterID)
			if !ok || (hasSeq && filterSeq != parsedSeq) {
				return nil, nil, nil
			}
			targetSeq = parsedSeq
		}
		if targetSeq <= 0 {
			return nil, nil, nil
		}
		f, err := d.Findings.Get(ctx, rootSession, targetSeq)
		if errors.Is(err, findings.ErrNotFound) {
			return nil, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		return []recordrelations.SharedFindingsRow{sharedFindingRow(rootSession, f)}, nil, nil
	}
	items, err := d.Findings.List(ctx, rootSession, 0)
	if err != nil {
		return nil, nil, err
	}
	out := make([]recordrelations.SharedFindingsRow, 0, len(items))
	for _, f := range items {
		out = append(out, sharedFindingRow(rootSession, f))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil, nil
}

func sharedFindingRow(rootSession string, f findings.Finding) recordrelations.SharedFindingsRow {
	var body *string
	if f.Body != "" {
		body = strPtr(f.Body)
	}
	return recordrelations.SharedFindingsRow{
		FindingId:    findings.FormatFindingID(rootSession, f.ID),
		Seq:          f.ID,
		Agent:        strPtr(f.Agent),
		Summary:      f.Summary,
		Body:         body,
		Ref:          f.Ref,
		CreatedAt:    formatRFC3339(f.TS),
		RowUntrusted: true,
	}
}
