package guidancedelivery

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerstate"
)

// An opening gives each worker one entry, for its latest round, gives all
// finished commands one entry, and accounts for every row exactly once.
func TestOwedEntriesCoverEveryRowOnce(t *testing.T) {
	for seed := uint64(1); seed <= 200; seed++ {
		rng := rand.New(rand.NewPCG(seed, seed^0x5bd1e995))
		var rows []OwedRow
		latest := map[string]int64{}
		commands := 0
		for i := range 1 + rng.IntN(12) {
			row := OwedRow{Row: owedresults.Row{Occurrence: owedresults.Occurrence{Kind: owedresults.KindScan, SourceID: fmt.Sprintf("scan-%d", i)}}}
			switch rng.IntN(4) {
			case 0:
			case 1:
				row.Kind, row.SourceID, row.Attempt = owedresults.KindProcess, fmt.Sprintf("cmd-%d", rng.IntN(3)), int64(i+1)
				commands++
			default:
				row.Kind, row.SourceID = owedresults.KindWorkerResult, fmt.Sprintf("job-%d", i)
				row.WorkerID, row.Round = fmt.Sprintf("worker-%d", rng.IntN(3)), int64(i+1)
				latest[row.WorkerID] = max(latest[row.WorkerID], row.Round)
				row.StandingState = workeroutcomes.JobStanding{Kind: workeroutcomes.StandingKnown, Standing: workerstate.ResultStanding(row.SourceID)}
			}
			rows = append(rows, row)
		}
		rng.Shuffle(len(rows), func(i, j int) { rows[i], rows[j] = rows[j], rows[i] })

		covered := map[owedresults.Occurrence]int{}
		workers := map[string]bool{}
		commandEntries := 0
		for _, entry := range owedEntries(rows) {
			for _, occurrence := range entry.Covers {
				covered[occurrence]++
			}
			if entry.Kind == owedresults.KindProcess {
				commandEntries++
			}
			if entry.WorkerID == "" {
				continue
			}
			if workers[entry.WorkerID] || entry.Round != latest[entry.WorkerID] {
				t.Fatalf("seed %d: entry %+v, latest rounds %v, workers already shown %v", seed, entry, latest, workers)
			}
			workers[entry.WorkerID] = true
			if string(entry.Standing) != entry.SourceID {
				t.Fatalf("seed %d: entry %+v carries another job's standing", seed, entry)
			}
			if len(entry.EarlierRounds) != len(entry.Covers)-1 {
				t.Fatalf("seed %d: %d covered rounds name %v as earlier", seed, len(entry.Covers), entry.EarlierRounds)
			}
		}
		if commandEntries != min(commands, 1) {
			t.Fatalf("seed %d: %d finished commands take %d entries", seed, commands, commandEntries)
		}
		for _, row := range rows {
			if covered[row.Occurrence] != 1 {
				t.Fatalf("seed %d: %+v covered %d times", seed, row.Occurrence, covered[row.Occurrence])
			}
		}
	}
}
