package resultlanding

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromotePathOrder is per-path merge ordering relative to pending sibling overlays.
type PromotePathOrder struct {
	Path         string
	Order        api.WorkerPromoteOrderKind
	PromoteAfter []string
	BlockedBy    []string
	finding      orderFinding
}

// orderFinding is what the order of one file rests on. The pack words it for the reader.
type orderFinding string

const (
	findingLandsAfter    orderFinding = "lands_after"
	findingUnknown       orderFinding = "unknown"
	findingPartlySettled orderFinding = "partly_settled"
	findingLandsFirst    orderFinding = "lands_first"
	findingEitherOrder   orderFinding = "either_order"
)

// kin names the jobs that share changes with jobID by building on each other:
// itself, what it carries, and what carries it.
func (c ChatResults) kin(ctx context.Context, jobID string) []string {
	kin := []string{jobID}
	if line, err := c.Of(jobID); err != nil {
		slog.WarnContext(ctx, "read what a result carries to order its landing", "job_id", jobID, "error", err)
	} else {
		for _, r := range line.Unlanded {
			kin = append(kin, r.JobID)
		}
	}
	carriers, _ := c.CarriedBy(jobID)
	for _, r := range carriers {
		kin = append(kin, r.JobID)
	}
	return kin
}

// enrichAssessmentPromoteOrders tries the results that change the same files
// before this one, to say how their landing and its own depend on each other.
func (r resultReader) enrichAssessmentPromoteOrders(ctx context.Context, chat ChatResults, task *api.WorkerTask, assessment *PromoteAssessment) error {
	assessment.PathOrders, assessment.Order = nil, ResultOrder{Kind: api.WorkerPromoteOrderIndependent}
	if chat.open != nil && chat.open.withoutOrder {
		return nil
	}
	if chat.open == nil {
		chat.open = &openResults{}
	}
	kin := chat.kin(ctx, task.ID)
	others := func(ids []string) []string {
		return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(kin, id) })
	}
	unread, err := r.unreadResults(ctx, chat)
	if err != nil {
		return err
	}
	unread = others(unread)
	shared, err := r.sharedFiles(ctx, chat, slices.Concat(assessment.CleanPaths, conflictPaths(*assessment)), kin)
	if err != nil {
		return err
	}
	siblings := map[string][]string{}
	for _, rel := range shared {
		ids, err := r.overlapJobsForPath(ctx, chat, rel, task.ID)
		if err != nil {
			return err
		}
		if ids = others(ids); len(ids) > 0 {
			siblings[rel] = idset.UnionSorted(unread, ids)
		}
	}
	switch {
	case len(siblings) > 0:
		assessment.PathOrders, assessment.Order = r.orderLanding(ctx, chat, task, *assessment, shared, siblings, unread)
	case len(unread) > 0:
		assessment.Order.Kind = api.WorkerPromoteOrderSequential
	}
	return nil
}

// orderLanding lands the siblings of a result on the project, alone and in
// turn, and looks how the files it shares with them merge then.
func (r resultReader) orderLanding(ctx context.Context, chat ChatResults, task *api.WorkerTask, assessment PromoteAssessment, files []string, siblings map[string][]string, unread []string) ([]PromotePathOrder, ResultOrder) {
	var writes []promoteMutation
	for _, merged := range assessment.MergeResults {
		writes = append(writes, promoteMutation{path: merged.Path, target: merged.Body, targetExists: true})
	}
	apart := func(rel string) bool { return !slices.Contains(files, rel) }
	keeps := decideLanding(ctx, conflictPaths(assessment), writes, nil).files
	now := slices.DeleteFunc(slices.Clone(keeps), apart)
	t := orderTrial{now: now, siblings: siblings, unknown: map[string]bool{}, breaks: map[string][]string{}, settles: map[string]bool{}, writes: map[string]int{}}
	t.order.apart = slices.ContainsFunc(keeps, apart)
	for _, id := range unread {
		t.unknown[id] = true
	}
	l, err := r.orderLandings(ctx, chat, task)
	if err != nil {
		slog.WarnContext(ctx, "read the project to order a landing", "job_id", task.ID, "error", err)
	}
	var all []string
	for _, ids := range siblings {
		all = idset.UnionSorted(all, ids)
	}
	judged := trialResult{task: task, checkpointID: assessment.checkpointID, conflicts: t.now, files: files}
	for _, id := range all {
		if err != nil || t.unknown[id] {
			t.unknown[id] = true
			continue
		}
		t.alone(ctx, l, judged, id)
	}
	if err == nil && len(t.now) > 0 && len(t.order.After) == 0 {
		t.inTurn(ctx, l, judged)
	}
	return t.settle(files, unread)
}

// orderTrial is what landing the siblings of one result first was found to do.
type orderTrial struct {
	// now are the shared files that keep the result from landing on the project as it is.
	now      []string
	siblings map[string][]string
	// unknown are the siblings that do not land now, or cannot be read.
	unknown map[string]bool
	// breaks names, by file, the siblings after which it no longer merges.
	breaks map[string][]string
	// settles are files in conflict now that merge after one of the siblings.
	settles map[string]bool
	// writes counts, by file, the siblings that change what the project holds.
	writes map[string]int
	order  ResultOrder
}

// alone lands one sibling on the project as it is.
func (t *orderTrial) alone(ctx context.Context, l *landings, judged trialResult, id string) {
	after, err := l.alone(ctx, id)
	var left []string
	if err == nil {
		left, err = l.conflicts(ctx, after, judged)
	}
	if err != nil {
		if !errors.Is(err, errDoesNotLand) {
			slog.WarnContext(ctx, "try another result to order a landing", "job_id", id, "error", err)
		}
		t.unknown[id] = true
		return
	}
	for rel := range after.writes {
		t.writes[rel]++
	}
	for _, rel := range t.now {
		t.settles[rel] = t.settles[rel] || !slices.Contains(left, rel)
	}
	if len(t.now) > 0 && len(left) == 0 && len(t.order.After) == 0 {
		t.order.After = []string{id}
	}
	broken := slices.DeleteFunc(left, func(rel string) bool { return slices.Contains(t.now, rel) })
	for _, rel := range broken {
		t.breaks[rel] = append(t.breaks[rel], id)
	}
	if len(broken) > 0 {
		t.order.Before = append(t.order.Before, id)
	}
}

// inTurn lands the siblings that change a file in conflict one after the other
// until its shared files merge. One that does not land is left out.
func (t *orderTrial) inTurn(ctx context.Context, l *landings, judged trialResult) {
	var tried []string
	for _, rel := range t.now {
		tried = idset.UnionSorted(tried, t.siblings[rel])
	}
	on := l.project
	var landed []string
	for _, id := range tried {
		if slices.Contains(on.landed, id) {
			continue
		}
		var next landedOn
		var err error
		if len(landed) == 0 {
			next, err = l.alone(ctx, id)
		} else {
			next, err = l.land(ctx, on, id)
		}
		if err != nil {
			continue
		}
		on, landed = next, append(landed, id)
		if left, err := l.conflicts(ctx, on, judged); err == nil && len(left) == 0 {
			t.order.After = landed
			return
		}
	}
}

// settle says of each shared file, and of the whole result, what was found.
func (t *orderTrial) settle(files, unread []string) ([]PromotePathOrder, ResultOrder) {
	after := t.order.After
	t.order.Before = slices.DeleteFunc(t.order.Before, func(id string) bool { return slices.Contains(after, id) })
	var rows []PromotePathOrder
	kinds := map[api.WorkerPromoteOrderKind]bool{
		api.WorkerPromoteOrderCleanIfFirst: len(t.order.Before) > 0, api.WorkerPromoteOrderSequential: len(unread) > 0,
	}
	for _, rel := range files {
		if len(t.siblings[rel]) == 0 {
			continue
		}
		row := t.file(rel)
		rows, kinds[row.Order] = append(rows, row), true
	}
	t.order.Kind = api.WorkerPromoteOrderIndependent
	switch {
	case kinds[api.WorkerPromoteOrderSequential]:
		t.order.Kind = api.WorkerPromoteOrderSequential
	case len(after) > 0:
		t.order.Kind = api.WorkerPromoteOrderCleanAfter
	case kinds[api.WorkerPromoteOrderCleanIfFirst] && len(t.now) > 0:
		t.order.Kind = api.WorkerPromoteOrderSequential
	case kinds[api.WorkerPromoteOrderCleanIfFirst]:
		t.order.Kind = api.WorkerPromoteOrderCleanIfFirst
	}
	return rows, t.order
}

func (t *orderTrial) file(rel string) PromotePathOrder {
	out := PromotePathOrder{Path: rel}
	siblings, conflicts := t.siblings[rel], slices.Contains(t.now, rel)
	unknown := slices.ContainsFunc(siblings, func(id string) bool { return t.unknown[id] && !slices.Contains(t.order.After, id) })
	if !conflicts {
		out.BlockedBy = slices.DeleteFunc(slices.Clone(t.breaks[rel]), func(id string) bool { return slices.Contains(t.order.After, id) })
	}
	switch {
	case conflicts && len(t.order.After) > 0:
		out.Order, out.PromoteAfter = api.WorkerPromoteOrderCleanAfter, t.order.After
		out.finding = findingLandsAfter
	case unknown || conflicts && t.writes[rel] > 1:
		out.Order = api.WorkerPromoteOrderSequential
		out.finding = findingUnknown
	case conflicts && t.settles[rel]:
		out.Order = api.WorkerPromoteOrderSequential
		out.finding = findingPartlySettled
	case len(out.BlockedBy) > 0:
		out.Order = api.WorkerPromoteOrderCleanIfFirst
		out.finding = findingLandsFirst
	default:
		out.Order = api.WorkerPromoteOrderIndependent
		if !conflicts {
			out.finding = findingEitherOrder
		}
	}
	return out
}

func pathOrderByPath(orders []PromotePathOrder) map[string]PromotePathOrder {
	out := map[string]PromotePathOrder{}
	for _, row := range orders {
		if row.Path == "" {
			continue
		}
		out[row.Path] = row
	}
	return out
}

// ResultOrder is how landing a result relates to the pending siblings. Only the
// files it shares with them decide it.
type ResultOrder struct {
	Kind api.WorkerPromoteOrderKind
	// After are the siblings after which the shared files merge, in the order
	// that was tried, and Before those after which one of them no longer does.
	After, Before []string
	// apart reports that a file no sibling touches keeps the result from landing too.
	apart bool
}

// settles reports that a result which does not land now does once After landed.
func (o ResultOrder) settles() bool { return len(o.After) > 0 && !o.apart }

// addPathOrders says of each file how it is ordered among the pending siblings.
func addPathOrders(ctx context.Context, rows []api.WorkerPromotePathStatus, orders []PromotePathOrder) error {
	byPath, notes := pathOrderByPath(orders), map[orderFinding]string{}
	for i := range rows {
		order := byPath[rows[i].Path]
		if order.finding == "" {
			continue
		}
		if _, rendered := notes[order.finding]; !rendered {
			note, err := guidance.RenderGuidance(ctx, "enrich/overlay-order-note", map[string]any{"finding": string(order.finding)})
			if err != nil {
				return fmt.Errorf("render the order note %s: %w", order.finding, err)
			}
			notes[order.finding] = strings.TrimSpace(note)
		}
		rows[i].PromoteOrder, rows[i].PromoteOrderNote = order.Order, notes[order.finding]
		rows[i].PromoteAfter, rows[i].BlockedBy = slices.Clone(order.PromoteAfter), slices.Clone(order.BlockedBy)
	}
	return nil
}
