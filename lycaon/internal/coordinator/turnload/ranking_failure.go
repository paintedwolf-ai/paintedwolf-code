package turnload

import (
	"fmt"
	"math"

	"github.com/lycaon/lycaon/internal/decide"
)

// RankingFailure identifies why selection could not complete.
type RankingFailure string

const (
	RankingUnavailable RankingFailure = "unavailable"
	RankingDisabled    RankingFailure = "disabled"
	RankingTimeout     RankingFailure = "timeout"
	RankingCanceled    RankingFailure = "canceled"
	RankingFault       RankingFailure = "fault"
)

// rankingFailure projects decide's classification of err onto the failure
// vocabulary the calling model sees.
func rankingFailure(err error) RankingFailure {
	switch decide.AbstainReasonFor(err) {
	case decide.AbstainEngineUnavailable:
		return RankingUnavailable
	case decide.AbstainEngineDisabled:
		return RankingDisabled
	case decide.AbstainDeadline:
		return RankingTimeout
	case decide.AbstainCanceled:
		return RankingCanceled
	default:
		return RankingFault
	}
}

func validateRanking(scores []float64, count int) error {
	if len(scores) != count {
		return fmt.Errorf("ranking returned %d scores for %d candidates", len(scores), count)
	}
	for _, score := range scores {
		if math.IsNaN(score) || math.IsInf(score, 0) || score < 0 || score > RankScoreCeiling {
			return fmt.Errorf("ranking returned an invalid score")
		}
	}
	return nil
}

// RequiresFullCatalog distinguishes selection failure from cancellation or abstention.
func (f RankingFailure) RequiresFullCatalog() bool {
	switch f {
	case RankingUnavailable, RankingDisabled, RankingTimeout, RankingFault:
		return true
	default:
		return false
	}
}
