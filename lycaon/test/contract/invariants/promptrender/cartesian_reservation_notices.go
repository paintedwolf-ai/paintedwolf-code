package promptrender

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
)

// reservationConflictCells is every state of another worker's claim on a path:
// held, changed, or changed while a third worker holds it, on the path itself, on a folder above it or on something
// below it, in the worker's own folder or in another one.
func reservationConflictCells() []guidance.RecordOutcomeNotice {
	const file, folder = "src/game/rules.go", "src/game"
	roots := []projectroot.RootRef{{ID: "app", Label: "app", IsPrimary: true}, {ID: "lib", Label: "lib"}}
	var out []guidance.RecordOutcomeNotice
	for _, root := range roots {
		for _, claim := range []call.Conflict{{Held: true}, {}, {Unreserved: true}} {
			for _, pair := range [][2]string{{file, file}, {folder, folder}, {file, folder}, {folder, file}} {
				own, other := pair[0], pair[1]
				display := projectroot.DisplayPath(roots, "app", root.ID, own)
				conflict := claim
				if other != own {
					conflict.Nested = projectroot.DisplayOverlapping(display, own, other)
				}
				out = append(out, guidance.RecordOutcomeNotice{
					Relation: recordrelations.PathReservations, RowID: display, Outcome: conflict.Outcome(), Other: conflict.Nested,
				})
			}
		}
	}
	return out
}

// runReservationNoticeRenders renders the notice of each conflict for a worker.
// A notice names the path that the other worker really claims.
func runReservationNoticeRenders(s *Stock, wr workerRep, sum *CartesianSummary) {
	for _, cell := range reservationConflictCells() {
		label := fmt.Sprintf("worker/reservation-notice:%s:%s:%s (%s)", cell.Outcome, cell.RowID, cell.Other, wr.ws.ID)
		lines := guidance.RenderRecordOutcomeNotices([]guidance.RecordOutcomeNotice{cell})
		if len(lines) != 1 {
			sum.Violations = append(sum.Violations, fmt.Sprintf("%s: rendered %d notices", label, len(lines)))
			continue
		}
		_, claim, _ := strings.Cut(lines[0], ": ")
		if !strings.Contains(claim, cell.Other) || strings.ContainsAny(claim, "{}") {
			sum.Violations = append(sum.Violations, label+": does not name the claimed path: "+lines[0])
		}
		sum.WorkerArtifactCount++
		viols := checkClaimsOnce(s, label, lines[0], wr.auth, wr.ws.ParentSessionMode, wr.ws.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, true)
		sum.Violations = append(sum.Violations, viols...)
	}
}
