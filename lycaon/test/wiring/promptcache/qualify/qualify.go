package qualify

import (
	"bytes"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// Options holds the declared limits.
type Options struct {
	// CellCostLimit bounds candidate cost per cell as a multiple of base cost.
	CellCostLimit *big.Rat
	// EfficiencySlack, when set, fails any candidate step whose reads fall
	// below (1 - slack) of its ideal reuse. Unset reports the distribution only.
	EfficiencySlack *big.Rat
}

// StepReport is one candidate step.
type StepReport struct {
	Sequence    int     `json:"sequence"`
	Step        int     `json:"step"`
	Producer    string  `json:"producer"`
	TotalInput  int     `json:"total_input"`
	Read        int     `json:"read"`
	Writes      int     `json:"writes"`
	Uncached    int     `json:"uncached"`
	IdealReuse  int     `json:"ideal_reuse"`
	SameSession bool    `json:"same_session,omitempty"`
	Efficiency  float64 `json:"efficiency,omitempty"`
	Cost        string  `json:"cost"`
	NoticeUnits int     `json:"notice_units,omitempty"`
	// Occurrences counts completion identities in each content unit.
	Occurrences []UnitOccurrences `json:"completion_occurrences,omitempty"`
	// Violations lists the host properties the step breaks.
	Violations []string `json:"violations,omitempty"`
}

// CompletionPresentation records how a coordinator session presented worker
// completions.
type CompletionPresentation struct {
	// NoticesPerHandle counts the added content units naming each completion.
	NoticesPerHandle map[string]int `json:"notices_per_handle"`
	// MaxNoticesPerSend is the most notice units one coordinator send added.
	MaxNoticesPerSend int `json:"max_notices_per_send"`
	// NoticeSteps lists the steps that added notice units, with their count.
	NoticeSteps map[int]int `json:"notice_steps"`
	// ExactlyOnce lists completions not presented by exactly one notice unit.
	ExactlyOnce []string `json:"exactly_once_violations,omitempty"`
	// OnePerSend lists steps adding more than one notice unit.
	OnePerSend []int `json:"one_per_send_violations,omitempty"`
}

// CellReport is one base/candidate pair.
type CellReport struct {
	Cell          string                 `json:"cell"`
	File          string                 `json:"file"`
	BaseCost      string                 `json:"base_cost"`
	CandidateCost string                 `json:"candidate_cost"`
	CostRatio     string                 `json:"cost_ratio"`
	MaxWindowUse  float64                `json:"max_window_use"`
	Completions   CompletionPresentation `json:"completions"`
	Steps         []StepReport           `json:"steps"`
	BaseSteps     []StepReport           `json:"base_steps"`
	Failures      []string               `json:"failures,omitempty"`

	base, candidate *big.Rat
	efficiencies    []efficiencySample
}

type efficiencySample struct {
	cell, route, producer string
	step                  int
	ideal, read           int
	value                 float64
	sameSession           bool
}

// Distribution summarizes per-step placement efficiency.
type Distribution struct {
	Steps   int                `json:"steps"`
	Min     float64            `json:"min"`
	P01     float64            `json:"p01"`
	P05     float64            `json:"p05"`
	P10     float64            `json:"p10"`
	Median  float64            `json:"median"`
	ByRoute map[string]float64 `json:"min_by_route"`
	Lowest  []string           `json:"lowest"`
	// SameSession and CrossSession split the steps by whether the best
	// earlier request came from the step's own session.
	SameSession  *Distribution `json:"same_session,omitempty"`
	CrossSession *Distribution `json:"cross_session,omitempty"`
}

// NegativeReport is one negative control: the candidate set with one cell
// replaced.
type NegativeReport struct {
	File     string     `json:"file"`
	Rejected bool       `json:"rejected"`
	Cell     CellReport `json:"cell"`
}

// Report is the whole qualification result.
type Report struct {
	Cells            []CellReport     `json:"cells"`
	BaseEfficiency   Distribution     `json:"base_efficiency"`
	Efficiency       Distribution     `json:"candidate_efficiency"`
	BaseTotal        string           `json:"base_total"`
	CandidateTotal   string           `json:"candidate_total"`
	SavingsPercent   string           `json:"savings_percent"`
	SuiteFloorPassed bool             `json:"suite_floor_passed"`
	Negatives        []NegativeReport `json:"negatives"`
	Failures         []string         `json:"failures,omitempty"`
	Passed           bool             `json:"passed"`
}

// Run qualifies every candidate cell against its base and checks that each
// negative capture is rejected.
func Run(baseDir, candidateDir, negativeDir string, opts Options) (Report, error) {
	files, err := captureFiles(baseDir)
	if err != nil {
		return Report{}, err
	}
	candidateFiles, err := captureFiles(candidateDir)
	if err != nil {
		return Report{}, err
	}
	if !slices.Equal(files, candidateFiles) {
		return Report{}, fmt.Errorf("base and candidate hold different cells: %v versus %v", files, candidateFiles)
	}
	if len(files) == 0 {
		return Report{}, fmt.Errorf("no captures in %s", baseDir)
	}

	var rep Report
	baseTotal, candTotal := new(big.Rat), new(big.Rat)
	var samples, baseSamples []efficiencySample
	for _, name := range files {
		cell, baseCell, err := evaluateCell(filepath.Join(baseDir, name), filepath.Join(candidateDir, name), opts)
		if err != nil {
			return Report{}, err
		}
		cell.File = name
		rep.Cells = append(rep.Cells, cell)
		baseTotal.Add(baseTotal, cell.base)
		candTotal.Add(candTotal, cell.candidate)
		samples = append(samples, cell.efficiencies...)
		baseSamples = append(baseSamples, baseCell.efficiencies...)
		for _, f := range cell.Failures {
			rep.Failures = append(rep.Failures, cell.Cell+": "+f)
		}
	}
	rep.Efficiency = splitDistribution(samples)
	rep.BaseEfficiency = splitDistribution(baseSamples)
	rep.BaseTotal = baseTotal.FloatString(2)
	rep.CandidateTotal = candTotal.FloatString(2)
	if baseTotal.Sign() > 0 {
		saved := new(big.Rat).Sub(baseTotal, candTotal)
		rep.SavingsPercent = new(big.Rat).Mul(new(big.Rat).Quo(saved, baseTotal), big.NewRat(100, 1)).FloatString(3)
	}
	rep.SuiteFloorPassed = candTotal.Cmp(baseTotal) <= 0
	if !rep.SuiteFloorPassed {
		rep.Failures = append(rep.Failures, fmt.Sprintf("suite cost %s exceeds base %s", rep.CandidateTotal, rep.BaseTotal))
	}

	if negativeDir != "" {
		negatives, err := captureFiles(negativeDir)
		if err != nil {
			return Report{}, err
		}
		if len(negatives) == 0 {
			return Report{}, fmt.Errorf("no negative captures in %s", negativeDir)
		}
		for _, name := range negatives {
			if !slices.Contains(files, name) {
				return Report{}, fmt.Errorf("negative %s has no candidate cell", name)
			}
			negPath, candPath := filepath.Join(negativeDir, name), filepath.Join(candidateDir, name)
			if same, err := sameBytes(negPath, candPath); err != nil {
				return Report{}, err
			} else if same {
				return Report{}, fmt.Errorf("negative %s is identical to the candidate", name)
			}
			cell, _, err := evaluateCell(filepath.Join(baseDir, name), negPath, opts)
			if err != nil {
				return Report{}, err
			}
			cell.File = name
			neg := NegativeReport{File: name, Rejected: len(cell.Failures) > 0, Cell: cell}
			rep.Negatives = append(rep.Negatives, neg)
			if !neg.Rejected {
				rep.Failures = append(rep.Failures, "negative control accepted: "+name)
			}
		}
	}
	rep.Passed = len(rep.Failures) == 0
	return rep, nil
}

func evaluateCell(basePath, candPath string, opts Options) (CellReport, CellReport, error) {
	base, err := LoadCapture(basePath)
	if err != nil {
		return CellReport{}, CellReport{}, err
	}
	cand, err := LoadCapture(candPath)
	if err != nil {
		return CellReport{}, CellReport{}, err
	}
	sched, err := Tariff()
	if err != nil {
		return CellReport{}, CellReport{}, err
	}
	profile, err := Profile(cand.Summary.Route, cand.Summary.Model, sched)
	if err != nil {
		return CellReport{}, CellReport{}, fmt.Errorf("%s: %w", candPath, err)
	}
	counter := Counter()
	baseSide, err := Replay(base, profile, counter, "base")
	if err != nil {
		return CellReport{}, CellReport{}, fmt.Errorf("%s: %w", basePath, err)
	}
	candSide, err := Replay(cand, profile, counter, "candidate")
	if err != nil {
		return CellReport{}, CellReport{}, fmt.Errorf("%s: %w", candPath, err)
	}

	cell := CellReport{Cell: cand.Summary.CellID, base: baseSide.Cost, candidate: candSide.Cost}
	cell.BaseCost = baseSide.Cost.FloatString(2)
	cell.CandidateCost = candSide.Cost.FloatString(2)
	fail := func(format string, args ...any) { cell.Failures = append(cell.Failures, fmt.Sprintf(format, args...)) }

	// Equivalent work: both runs completed the same verified work on the same cell.
	for _, r := range comparability(base, cand) {
		fail("comparability: %s", r)
	}
	for _, r := range baseSide.Integrity {
		fail("base integrity: %s", r)
	}
	for _, r := range candSide.Integrity {
		fail("candidate integrity: %s", r)
	}

	// Per-cell modeled cost.
	if baseSide.Cost.Sign() > 0 {
		ratio := new(big.Rat).Quo(candSide.Cost, baseSide.Cost)
		cell.CostRatio = ratio.FloatString(4)
		if ratio.Cmp(opts.CellCostLimit) > 0 {
			fail("cost %s exceeds base %s by more than the %s cell limit", cell.CandidateCost, cell.BaseCost, opts.CellCostLimit.FloatString(2))
		}
	}

	cell.Completions = presentation(candSide.Steps)
	for _, s := range candSide.Steps {
		sr := stepReport(s, cand.Summary.WindowTokens)
		if s.IdealReuse > 0 {
			cell.efficiencies = append(cell.efficiencies, efficiencySample{
				cell: cell.Cell, route: cand.Summary.Route, producer: s.Producer, step: s.StepIndex,
				ideal: s.IdealReuse, read: s.Read, value: sr.Efficiency, sameSession: s.IdealFromSession,
			})
			if opts.EfficiencySlack != nil {
				floor := new(big.Rat).Sub(big.NewRat(1, 1), opts.EfficiencySlack)
				if new(big.Rat).SetFrac64(int64(s.Read), int64(s.IdealReuse)).Cmp(floor) < 0 {
					fail("step %d reads %d of %d reusable tokens", s.StepIndex, s.Read, s.IdealReuse)
				}
			}
		}
		if cand.Summary.WindowTokens > 0 {
			cell.MaxWindowUse = max(cell.MaxWindowUse, float64(s.TotalInput)/float64(cand.Summary.WindowTokens))
		}
		for _, v := range sr.Violations {
			fail("step %d %s", s.StepIndex, v)
		}
		cell.Steps = append(cell.Steps, sr)
	}

	baseCell := CellReport{Cell: base.Summary.CellID}
	for _, s := range baseSide.Steps {
		cell.BaseSteps = append(cell.BaseSteps, stepReport(s, base.Summary.WindowTokens))
		if s.IdealReuse > 0 {
			baseCell.efficiencies = append(baseCell.efficiencies, efficiencySample{
				cell: baseCell.Cell, route: base.Summary.Route, producer: s.Producer, step: s.StepIndex,
				ideal: s.IdealReuse, read: s.Read, value: float64(s.Read) / float64(s.IdealReuse),
				sameSession: s.IdealFromSession,
			})
		}
	}
	return cell, baseCell, nil
}

// stepReport records one replayed step and the host properties it breaks.
func stepReport(s Step, window int) StepReport {
	sr := StepReport{
		Sequence: s.Sequence, Step: s.StepIndex, Producer: s.Producer,
		TotalInput: s.TotalInput, Read: s.Read, Writes: s.Writes(), Uncached: s.Uncached,
		IdealReuse: s.IdealReuse, SameSession: s.IdealFromSession, Cost: s.Cost.FloatString(2),
		NoticeUnits: len(s.CompletionNotices), Occurrences: s.Occurrences,
	}
	if s.IdealReuse > 0 {
		sr.Efficiency = float64(s.Read) / float64(s.IdealReuse)
	}
	if window > 0 && s.TotalInput > window {
		sr.Violations = append(sr.Violations, fmt.Sprintf("input %d exceeds the %d-token window", s.TotalInput, window))
	}
	if s.VolatileTailMarked > 0 {
		sr.Violations = append(sr.Violations, "marks its volatile tail")
	}
	if s.TopLevelMarker {
		sr.Violations = append(sr.Violations, "carries a request-level cache marker")
	}
	return sr
}

func comparability(base, cand Capture) []string {
	var reasons []string
	b, c := base.Summary, cand.Summary
	for _, f := range []struct{ name, b, c string }{
		{"cell_id", b.CellID, c.CellID},
		{"workload", b.Workload, c.Workload},
		{"window_mode", b.WindowMode, c.WindowMode},
		{"route", b.Route, c.Route},
		{"model", b.Model, c.Model},
		{"decider_mode", b.DeciderMode, c.DeciderMode},
	} {
		if f.b == "" || f.b != f.c {
			reasons = append(reasons, fmt.Sprintf("%s %q versus %q", f.name, f.b, f.c))
		}
	}
	if b.WindowTokens <= 0 || b.WindowTokens != c.WindowTokens {
		reasons = append(reasons, fmt.Sprintf("window_tokens %d versus %d", b.WindowTokens, c.WindowTokens))
	}
	for _, side := range []struct {
		tag string
		c   Capture
	}{{"base", base}, {"candidate", cand}} {
		s := side.c.Summary
		if s.Outcome != "complete" {
			reasons = append(reasons, fmt.Sprintf("%s outcome %q", side.tag, s.Outcome))
		}
		if s.PostBootBlocked > 0 || s.Boot1PostBootBlocked > 0 || s.Boot2PostBootBlocked > 0 || len(s.BlockedEgress) > 0 {
			reasons = append(reasons, side.tag+" blocked egress")
		}
		var coord, worker, utility int
		for _, ex := range side.c.Exchanges {
			switch ex.Producer {
			case producerCoordinator:
				coord++
			case producerWorker:
				worker++
			default:
				utility++
			}
		}
		if s.TotalExchanges != len(side.c.Exchanges) || coord != s.CoordinatorCalls || worker != s.WorkerCalls || utility != s.UtilityCalls {
			reasons = append(reasons, fmt.Sprintf("%s producer counts %d/%d/%d versus summary %d/%d/%d of %d",
				side.tag, coord, worker, utility, s.CoordinatorCalls, s.WorkerCalls, s.UtilityCalls, s.TotalExchanges))
		}
	}
	if b.Completion != c.Completion {
		reasons = append(reasons, fmt.Sprintf("completed work %+v versus %+v", b.Completion, c.Completion))
	}
	if b.CoordinatorCalls != c.CoordinatorCalls || b.WorkerCalls != c.WorkerCalls {
		reasons = append(reasons, fmt.Sprintf("coordinator/worker sends %d/%d versus %d/%d",
			b.CoordinatorCalls, b.WorkerCalls, c.CoordinatorCalls, c.WorkerCalls))
	}
	return reasons
}

func presentation(steps []Step) CompletionPresentation {
	p := CompletionPresentation{NoticesPerHandle: map[string]int{}, NoticeSteps: map[int]int{}}
	for _, s := range steps {
		for _, h := range s.OwedHandles {
			if _, ok := p.NoticesPerHandle[h]; !ok {
				p.NoticesPerHandle[h] = 0
			}
		}
		for _, unit := range s.CompletionNotices {
			for _, h := range unit {
				p.NoticesPerHandle[h]++
			}
		}
		if n := len(s.CompletionNotices); n > 0 {
			p.NoticeSteps[s.StepIndex] = n
			p.MaxNoticesPerSend = max(p.MaxNoticesPerSend, n)
			if n > 1 {
				p.OnePerSend = append(p.OnePerSend, s.StepIndex)
			}
		}
	}
	for h, n := range p.NoticesPerHandle {
		if n != 1 {
			p.ExactlyOnce = append(p.ExactlyOnce, fmt.Sprintf("%s:%d", h, n))
		}
	}
	sort.Strings(p.ExactlyOnce)
	return p
}

func splitDistribution(samples []efficiencySample) Distribution {
	d := distribution(samples)
	var same, cross []efficiencySample
	for _, s := range samples {
		if s.sameSession {
			same = append(same, s)
		} else {
			cross = append(cross, s)
		}
	}
	sd, cd := distribution(same), distribution(cross)
	d.SameSession, d.CrossSession = &sd, &cd
	return d
}

func distribution(samples []efficiencySample) Distribution {
	d := Distribution{Steps: len(samples), ByRoute: map[string]float64{}}
	if len(samples) == 0 {
		return d
	}
	sorted := slices.Clone(samples)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].value < sorted[j].value })
	at := func(q float64) float64 { return sorted[int(q*float64(len(sorted)-1))].value }
	d.Min, d.P01, d.P05, d.P10, d.Median = sorted[0].value, at(0.01), at(0.05), at(0.10), at(0.5)
	for _, s := range sorted {
		if v, ok := d.ByRoute[s.route]; !ok || s.value < v {
			d.ByRoute[s.route] = s.value
		}
	}
	for _, s := range sorted[:min(15, len(sorted))] {
		d.Lowest = append(d.Lowest, fmt.Sprintf("%s step %d %s read %d of %d (%.4f) same_session=%v", s.cell, s.step, s.producer, s.read, s.ideal, s.value, s.sameSession))
	}
	return d
}

func captureFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

func sameBytes(a, b string) (bool, error) {
	x, err := os.ReadFile(a)
	if err != nil {
		return false, err
	}
	y, err := os.ReadFile(b)
	if err != nil {
		return false, err
	}
	return bytes.Equal(x, y), nil
}
