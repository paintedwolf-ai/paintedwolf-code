package coordinationrecords

import (
	"context"
	"sort"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// readSecrets projects secretcap.Service.List onto secrets rows.
// Secret values are never fetched or projected.
func (d Deps) readSecrets(ctx context.Context, req recordrelations.Request) ([]recordrelations.SecretsRow, []recordrelations.Incomplete, error) {
	items, err := d.Secrets.List(ctx, d.ProjectID, d.ChatSessionID)
	if err != nil {
		return nil, nil, err
	}
	filterRef, _ := req.Equal["reference"].(string)
	filterName, _ := req.Equal["name"].(string)
	out := make([]recordrelations.SecretsRow, 0, len(items))
	for _, m := range items {
		if filterRef != "" && m.Reference != filterRef {
			continue
		}
		if filterName != "" && m.Name != filterName {
			continue
		}
		var entropy *int64
		if m.EntropyBits > 0 {
			entropy = int64Ptr(m.EntropyBits)
		}
		out = append(out, recordrelations.SecretsRow{
			Reference:       m.Reference,
			Name:            m.Name,
			Variable:        strPtr(m.Variable),
			Purpose:         strPtr(m.Purpose),
			Scope:           api.ManagedSecretScope(m.Scope),
			ChatTitle:       strPtr(m.ChatTitle),
			ChatDeleted:     boolInt64(m.ChatDeleted),
			Origin:          m.Origin,
			Custody:         strPtr(string(m.Custody)),
			Format:          strPtr(m.Format),
			EntropyBits:     entropy,
			State:           m.State,
			Version:         m.Version,
			CreatedAt:       m.CreatedAt,
			AgentUseEndsAt:  m.AgentUseEndsAt,
			ValueReplacedAt: m.ValueReplacedAt,
			LastUsedAt:      m.LastUsedAt,
			UseCount:        m.UseCount,
			LastRevealedAt:  m.LastRevealedAt,
			RevealCount:     m.RevealCount,
			RowUntrusted:    m.Purpose != "" || m.ChatTitle != "",
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Reference < out[j].Reference })
	return out, nil, nil
}
