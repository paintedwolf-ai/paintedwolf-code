package project

import (
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

func ToAPI(p *Project) api.Project {
	if p == nil {
		return api.Project{}
	}
	out := api.Project{
		ID:              p.ID,
		Roots:           make([]api.ProjectRoot, 0, len(p.Roots)),
		OutsideRootID:   p.Outside.ID,
		RootsGeneration: p.RootsGeneration,
		SessionCount:    p.SessionCount,
		Starred:         p.Starred,
		IsDraft:         p.IsDraft,
		LastOpenedAt:    p.LastOpenedAt,
		CreatedAt:       p.CreatedAt,
		Fault:           p.Fault,
	}
	if p.Promotion != nil {
		out.Promotion = &api.ProjectPromotion{
			PromotionID:     p.Promotion.ID,
			DestinationPath: p.Promotion.DestinationPath,
			InitGit:         p.Promotion.InitGit,
			Phase:           string(p.Promotion.Phase),
			RecoveryCode:    reportedRecoveryCode(p.Promotion),
			WaitingFor:      string(p.Promotion.WaitingFor()),
			UpdatedAt:       p.Promotion.UpdatedAt,
		}
	}
	if p.LeftoverDraft != "" {
		out.LeftoverDraftPath = p.LeftoverDraft
	}
	if name := strings.TrimSpace(p.Name); name != "" {
		out.Name = &name
	}
	if p.LastActivityAt != nil {
		t := *p.LastActivityAt
		out.LastActivityAt = &t
	}
	if id := strings.TrimSpace(p.CoverArtifactID); id != "" {
		out.CoverArtifactID = &id
		if root := strings.TrimSpace(p.CoverRootSessionID); root != "" {
			out.CoverRootSessionID = &root
		}
		if src := strings.TrimSpace(p.CoverSource); src != "" {
			out.CoverSource = &src
		}
		if p.CoverUpdatedAt != nil {
			t := *p.CoverUpdatedAt
			out.CoverUpdatedAt = &t
		}
	}
	for _, r := range p.Roots {
		wr := api.ProjectRoot{
			ID:        r.ID,
			Path:      r.Path,
			Label:     r.Label,
			IsPrimary: r.IsPrimary,
			AddedAt:   r.AddedAt,
			Kind:      string(r.Kind),
		}
		if hash := strings.TrimSpace(r.GitRemoteHash); hash != "" {
			wr.GitRemoteHash = &hash
		}
		out.Roots = append(out.Roots, wr)
	}
	return out
}

func ToFolderDetectProject(p *Project, resolved string) api.FolderDetectProject {
	if p == nil {
		return api.FolderDetectProject{}
	}
	name := DisplayName(p)
	if name == "" {
		name = NameFromFolderPath(resolved)
	}
	return api.FolderDetectProject{
		ID:           p.ID,
		Name:         name,
		Roots:        ToAPI(p).Roots,
		IsSingleRoot: IsSingleRootForPath(p, resolved),
		LastOpenedAt: p.LastOpenedAt,
	}
}

// storeFailedCode is reported beside the stored PromotionRecoveryCode values and
// is never one of them: the store is what failed.
const storeFailedCode = "store_failed"

// reportedRecoveryCode is the reason a promotion stopped. One that waits has not
// stopped.
func reportedRecoveryCode(promotion *Promotion) string {
	switch {
	case promotion.WaitingFor() != PromotionWaitNone:
		return ""
	case promotion.RecoveryCode == PromotionRecoveryNone && promotion.Outcome.StoreFailed:
		return storeFailedCode
	}
	return string(promotion.RecoveryCode)
}
