package findings

import (
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

// BuildDigestFromRows maps internal rows into a FindingsDigest wire shape. Its
// revision is the newest row's id, the revision that row's event carries.
func BuildDigestFromRows(rows []Finding) api.FindingsDigest {
	out := make([]api.Finding, 0, len(rows))
	var newest int64
	for _, f := range rows {
		out = append(out, ToWire(f))
		newest = max(newest, f.ID)
	}
	return api.FindingsDigest{
		Findings: out,
		Revision: uint64(newest),
	}
}

// ToWire maps an internal finding row to the API shape.
func ToWire(f Finding) api.Finding {
	ts := ""
	if !f.TS.IsZero() {
		ts = f.TS.UTC().Format(time.RFC3339)
	}
	return api.Finding{
		ID:         f.ID,
		Body:       f.Body,
		HasBody:    f.Body != "" || f.HasBody,
		Agent:      f.Agent,
		Summary:    f.Summary,
		Ref:        f.Ref,
		RecordedAt: ts,
	}
}
