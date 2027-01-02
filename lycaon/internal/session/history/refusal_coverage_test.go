package history

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// A compacted view covers everything behind a refusal once a reply answers it,
// also when the refused draft was withdrawn. Until then it ends before it.
func TestAViewCoversARefusalOnceItIsAnswered(t *testing.T) {
	const rows = 5
	for refusal := 2; refusal <= rows; refusal++ {
		for reply := 0; reply <= rows; reply++ {
			if reply == refusal {
				continue
			}
			t.Run(fmt.Sprintf("refusal=%d/reply=%d", refusal, reply), func(t *testing.T) {
				view := &store.CompactionView{CoveredThroughOrd: rows}
				for ord := 1; ord <= rows; ord++ {
					row := api.Message{ID: fmt.Sprintf("row-%d", ord), Ord: int64(ord), Role: api.MessageRoleUser, Origin: api.MessageOriginUser}
					switch ord {
					case refusal:
						row.Origin, row.Authority = api.MessageOriginHost, api.ContentAuthoritySystem
						row.Visibility, row.Kind = api.MessageVisibilityInternal, api.MessageKindCoordinatorGuidance
						row.HostSignalID = api.DraftRecoverySignal("withdrawn", "refusal")
					case reply:
						row.Role, row.Origin = api.MessageRoleAssistant, api.MessageOriginModel
					}
					view.Messages = append(view.Messages, row)
				}
				want := int64(refusal - 1)
				if reply > refusal {
					want = rows
				}
				if got := viewEffectiveCoveredThrough(view, nil); got != want {
					t.Fatalf("the view covers through %d, want %d", got, want)
				}
			})
		}
	}
}
