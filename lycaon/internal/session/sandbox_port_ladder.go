package session

import (
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
)

const localPortOnceOption = "approve_local_port_once"

// portAuthorityLadder builds the standard duration ladder (once, day, chat,
// project, device) for one or more LocalPort subjects. Each lease option binds
// one grant delta per port subject.
func portAuthorityLadder(action hitl.ProposedAction, ports []hitl.LocalPort) []hitl.ApprovalOption {
	once := hitl.CurrentActionOption()
	once.ID = localPortOnceOption
	once.Coverage = "only this invocation"
	once.ReaskWhen = "a later action needs local-network authority"

	now := time.Now().UTC()
	chatSessionID := action.Scope.ChatSession()
	coverage := hitl.LocalPortsCoverage(ports)

	makeScopeOffer := func(scope hitl.ApprovalGrantScope, rung hitl.ApprovalOptionRung, title, expiresWhen, reaskWhen string, ttlSeconds int, expiresAt *time.Time) hitl.ApprovalGrantOffer {
		deltas := make([]hitl.ApprovalAuthorityDelta, 0, len(ports))
		var primaryGrant hitl.ApprovalGrant
		for i, lp := range ports {
			lpCopy := lp
			idChat, idProject := chatSessionID, action.Scope.ProjectID
			grantChat, grantProject, grantProjectDir := chatSessionID, action.Scope.ProjectID, action.Scope.ProjectDir
			switch scope {
			case hitl.ApprovalGrantScopeOnce, hitl.ApprovalGrantScopeChat:
				// Bound to this chat and project.
			case hitl.ApprovalGrantScopeProject:
				idChat, grantChat = "", ""
			case hitl.ApprovalGrantScopeDevice:
				idChat, idProject = "", ""
				grantChat, grantProject, grantProjectDir = "", "", ""
			}
			id := hitl.ApprovalGrantID(scope, hitl.ApprovalGrantCategoryLocalPort, lpCopy.Pattern(), idChat, idProject, hitl.ApprovalGrantWitness{}, nil)
			if ttlSeconds > 0 {
				id += "-1d"
			}
			grant := hitl.ApprovalGrant{
				ID:            id,
				Scope:         scope,
				Predicate:     hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: lpCopy.Pattern(), LocalPort: &lpCopy},
				ChatSessionID: grantChat,
				ProjectID:     grantProject,
				ProjectDir:    grantProjectDir,
				Title:         title,
				Coverage:      lpCopy.Coverage(),
				GrantedAt:     now,
				ExpiresAt:     expiresAt,
				TTLSeconds:    ttlSeconds,
				ExpiresWhen:   expiresWhen,
				ReaskWhen:     reaskWhen,
				Source:        "checkpoint",
			}
			if i == 0 {
				primaryGrant = grant
			}
			deltas = append(deltas, hitl.ApprovalAuthorityDelta{
				Kind:  hitl.AuthorityGrant,
				Grant: &grant,
			})
		}
		together := primaryGrant
		together.Coverage = coverage
		return hitl.ApprovalGrantOffer{
			ID:          primaryGrant.ID,
			Rung:        rung,
			Scope:       scope,
			Title:       title,
			Coverage:    together.CoverageWithReach(),
			ExpiresWhen: expiresWhen,
			ReaskWhen:   reaskWhen,
			TTLSeconds:  ttlSeconds,
			Grant:       primaryGrant,
			Authority:   deltas,
		}
	}

	day := makeScopeOffer(
		hitl.ApprovalGrantScopeChat, hitl.ApprovalRungDay,
		hitl.TitleAllowFor1Day, hitl.ExpiresIn1DayOrChatDeleted,
		"a port or direction outside this grant is needed",
		hitl.DayRungTTLSeconds, nil,
	)
	chat := makeScopeOffer(
		hitl.ApprovalGrantScopeChat, hitl.ApprovalRungChat,
		hitl.TitleAllowForThisChat, hitl.ExpiresWhenChatDeleted,
		"a port or direction outside this grant is needed",
		0, nil,
	)
	projectExpiry := now.Add(hitl.ProjectLeaseDuration)
	project := makeScopeOffer(
		hitl.ApprovalGrantScopeProject, hitl.ApprovalRungProject,
		hitl.TitleAllowForThisProject, hitl.ExpiresIn7DaysOrRevoked,
		"a port or direction outside this grant is needed or the project changes",
		0, &projectExpiry,
	)
	if !action.Scope.HasProjectIdentity() {
		project = hitl.DisabledOffer(project, hitl.NoteNoProjectOpen)
	}
	deviceExpiry := now.Add(hitl.DeviceLeaseDuration)
	device := makeScopeOffer(
		hitl.ApprovalGrantScopeDevice, hitl.ApprovalRungDevice,
		hitl.TitleAllowOnThisDevice, hitl.ExpiresIn30DaysOrRevoked,
		"a port or direction outside this grant is needed",
		0, &deviceExpiry,
	)

	return []hitl.ApprovalOption{
		once,
		hitl.GrantOption(day),
		hitl.GrantOption(chat),
		hitl.GrantOption(project),
		hitl.GrantOption(device),
	}
}
