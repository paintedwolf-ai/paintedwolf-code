package promptcachesim

import (
	"fmt"
	"math/big"
	"strconv"
	"time"

	"github.com/lycaon/lycaon/internal/pricing"
)

// PriceSchedule holds exact rational multipliers and optional USD per-1k base
// input rate. Missing rates keep Unpriced=true and are never silently zeroed.
type PriceSchedule struct {
	Name             string
	Currency         string
	Unpriced         bool
	UnpricedReason   string
	BaseInputPer1K   *big.Rat
	ReadMultiplier   *big.Rat
	WriteMultipliers map[time.Duration]*big.Rat
}

// UnpricedSchedule marks a route whose pricing is unknown or omitted.
func UnpricedSchedule(reason string) PriceSchedule {
	if reason == "" {
		reason = "missing_rate"
	}
	return PriceSchedule{
		Name:           "unpriced",
		Unpriced:       true,
		UnpricedReason: reason,
	}
}

// SyntheticTariff builds an exact rational PriceSchedule in base-input-equivalent
// units (e.g. read="0.05", write5m="1.25", write1h="2").
func SyntheticTariff(name, readRate, write5mRate, write1hRate string) (PriceSchedule, error) {
	readRat, err := parseRat("readRate", readRate)
	if err != nil {
		return PriceSchedule{}, err
	}
	w5m, err := parseRat("write5mRate", write5mRate)
	if err != nil {
		return PriceSchedule{}, err
	}
	w1h, err := parseRat("write1hRate", write1hRate)
	if err != nil {
		return PriceSchedule{}, err
	}
	return PriceSchedule{
		Name:           name,
		Currency:       "base_units",
		ReadMultiplier: readRat,
		WriteMultipliers: map[time.Duration]*big.Rat{
			5 * time.Minute: w5m,
			time.Hour:       w1h,
		},
	}, nil
}

// PriceScheduleFromRate builds a PriceSchedule from a sourced pricing.Rate for
// a call of promptTokens. If InputPer1K is absent, Unpriced is set to true.
func PriceScheduleFromRate(name string, rate pricing.Rate, promptTokens int) PriceSchedule {
	tier := rate.ForPrompt(promptTokens)
	if tier.InputPer1K == nil || *tier.InputPer1K <= 0 {
		return UnpricedSchedule("missing_base_input_rate")
	}
	base := floatToRat(*tier.InputPer1K)
	sched := PriceSchedule{
		Name:             name,
		Currency:         tier.Currency,
		BaseInputPer1K:   base,
		WriteMultipliers: make(map[time.Duration]*big.Rat),
	}
	if sched.Currency == "" {
		sched.Currency = "USD"
	}
	if tier.CacheReadPer1K != nil {
		sched.ReadMultiplier = new(big.Rat).Quo(floatToRat(*tier.CacheReadPer1K), base)
	}
	if tier.CacheWritePer1K != nil {
		sched.WriteMultipliers[5*time.Minute] = new(big.Rat).Quo(floatToRat(*tier.CacheWritePer1K), base)
	}
	if tier.CacheWrite1HPer1K != nil {
		sched.WriteMultipliers[time.Hour] = new(big.Rat).Quo(floatToRat(*tier.CacheWrite1HPer1K), base)
	}
	return sched
}

// BillingBins partitions modeled input into strictly disjoint categories.
// Invariant: Read + sum(WriteByTTL) + Uncached == TotalInput.
type BillingBins struct {
	TotalInput int
	Read       int
	WriteByTTL map[time.Duration]int
	Uncached   int
}

// TotalWrites returns the sum of tokens written across all TTL tiers.
func (b BillingBins) TotalWrites() int {
	sum := 0
	for _, n := range b.WriteByTTL {
		sum += n
	}
	return sum
}

// VerifyConservation asserts that Read, WriteByTTL, and Uncached are
// non-negative, disjoint, and sum exactly to TotalInput.
func (b BillingBins) VerifyConservation() error {
	if b.TotalInput < 0 || b.Read < 0 || b.Uncached < 0 {
		return fmt.Errorf("billing bins contain negative count: total=%d read=%d uncached=%d", b.TotalInput, b.Read, b.Uncached)
	}
	written := 0
	for ttl, n := range b.WriteByTTL {
		if n < 0 {
			return fmt.Errorf("billing bin write[%s] is negative: %d", ttl, n)
		}
		written += n
	}
	sum := b.Read + written + b.Uncached
	if sum != b.TotalInput {
		return fmt.Errorf("billing conservation violated: read(%d)+write(%d)+uncached(%d)=%d != total(%d)",
			b.Read, written, b.Uncached, sum, b.TotalInput)
	}
	return nil
}

// CostReport carries exact rational modeled input cost.
// BaseEquivalent = U + rateRead*R + sum(rateWrite[t]*W[t]).
// USD = BaseEquivalent * BaseInputPer1K / 1000 when BaseInputPer1K is known.
type CostReport struct {
	BaseEquivalent *big.Rat
	USD            *big.Rat
	Currency       string
	Unpriced       bool
	UnpricedReason string
}

// ComputeCost validates bin conservation and computes exact rational costs.
func ComputeCost(bins BillingBins, schedule PriceSchedule) (CostReport, error) {
	if err := bins.VerifyConservation(); err != nil {
		return CostReport{}, err
	}
	if schedule.Unpriced {
		return CostReport{
			Unpriced:       true,
			UnpricedReason: schedule.UnpricedReason,
		}, nil
	}
	total := big.NewRat(int64(bins.Uncached), 1)
	if bins.Read > 0 {
		if schedule.ReadMultiplier == nil {
			return CostReport{Unpriced: true, UnpricedReason: "missing_read_rate"}, nil
		}
		term := new(big.Rat).Mul(schedule.ReadMultiplier, big.NewRat(int64(bins.Read), 1))
		total.Add(total, term)
	}
	for ttl, count := range bins.WriteByTTL {
		if count == 0 {
			continue
		}
		mult, ok := schedule.WriteMultipliers[ttl]
		if !ok || mult == nil {
			return CostReport{
				Unpriced:       true,
				UnpricedReason: fmt.Sprintf("missing_write_rate_%s", ttl),
			}, nil
		}
		term := new(big.Rat).Mul(mult, big.NewRat(int64(count), 1))
		total.Add(total, term)
	}
	report := CostReport{
		BaseEquivalent: total,
		Currency:       schedule.Currency,
	}
	if schedule.BaseInputPer1K != nil {
		usd := new(big.Rat).Mul(total, schedule.BaseInputPer1K)
		usd.Quo(usd, big.NewRat(1000, 1))
		report.USD = usd
	}
	return report, nil
}

// SumCosts adds multiple CostReports in exact rational arithmetic.
// If any input is Unpriced, the sum is Unpriced and never silently drops it.
func SumCosts(reports ...CostReport) CostReport {
	baseSum := new(big.Rat)
	var usdSum *big.Rat
	allUSD := len(reports) > 0
	currency := ""
	for _, r := range reports {
		if r.Unpriced {
			reason := r.UnpricedReason
			if reason == "" {
				reason = "unpriced_component"
			}
			return CostReport{Unpriced: true, UnpricedReason: reason}
		}
		if r.BaseEquivalent != nil {
			baseSum.Add(baseSum, r.BaseEquivalent)
		}
		if r.USD != nil {
			if usdSum == nil {
				usdSum = new(big.Rat)
			}
			usdSum.Add(usdSum, r.USD)
		} else {
			allUSD = false
		}
		if currency == "" {
			currency = r.Currency
		}
	}
	if !allUSD {
		usdSum = nil
	}
	return CostReport{
		BaseEquivalent: baseSum,
		USD:            usdSum,
		Currency:       currency,
	}
}

func parseRat(label, s string) (*big.Rat, error) {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("invalid rational %s %q", label, s)
	}
	return r, nil
}

func floatToRat(v float64) *big.Rat {
	s := strconv.FormatFloat(v, 'f', -1, 64)
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return new(big.Rat).SetFloat64(v)
	}
	return r
}
