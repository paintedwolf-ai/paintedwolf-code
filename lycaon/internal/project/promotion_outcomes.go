package project

import "sync"

// promotionOutcomes holds each project's last PromotionOutcome for this engine run.
type promotionOutcomes struct {
	byProject sync.Map
}

func (o *promotionOutcomes) set(projectID string, outcome PromotionOutcome) {
	if outcome == (PromotionOutcome{}) {
		o.byProject.Delete(projectID)
		return
	}
	o.byProject.Store(projectID, outcome)
}

// of returns the outcome to show with a promotion, with what it waits for.
func (o *promotionOutcomes) of(promotion *Promotion) PromotionOutcome {
	if promotion == nil {
		return PromotionOutcome{}
	}
	stored, _ := o.byProject.Load(promotion.ProjectID)
	outcome, _ := stored.(PromotionOutcome)
	copied := *promotion
	copied.Outcome = outcome
	outcome.WaitingFor = copied.WaitingFor()
	return outcome
}
