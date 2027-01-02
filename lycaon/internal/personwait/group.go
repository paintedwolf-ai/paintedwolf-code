package personwait

import (
	"context"
	"sync"
	"time"
)

// Group is work that feeds each other, such as the stages of a pipeline. While
// any of it waits on a person, every budget that joined the group is paused.
type Group struct {
	outer   *Group
	mu      sync.Mutex
	waiting int
	members map[*Budget]func()
}

type groupKey struct{}

// WithGroup starts a group of the work under ctx, inside any group of ctx.
func WithGroup(ctx context.Context) context.Context {
	outer, _ := ctx.Value(groupKey{}).(*Group)
	group := &Group{outer: outer, members: map[*Budget]func(){}}
	return WithObserver(context.WithValue(ctx, groupKey{}, group), group)
}

// Limit gives the work under ctx a budget of run time and runs spent once it
// is used up. The budget pauses for that work and for every group ctx is part
// of. Close the budget when the work has ended.
func Limit(ctx context.Context, clock Clock, limit time.Duration, spent func()) (context.Context, *Budget) {
	budget := newBudget(clock, limit, spent)
	budget.group, _ = ctx.Value(groupKey{}).(*Group)
	for group := budget.group; group != nil; group = group.outer {
		group.join(budget)
	}
	budget.release()
	return WithObserver(ctx, budget), budget
}

func (b *Budget) leaveGroups() {
	for group := b.group; group != nil; group = group.outer {
		group.leave(b)
	}
}

func (g *Group) join(budget *Budget) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.members[budget] = func() {}
	if g.waiting > 0 {
		g.members[budget] = budget.BeginHumanWait()
	}
}

func (g *Group) leave(budget *Budget) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if end, member := g.members[budget]; member {
		end()
		delete(g.members, budget)
	}
}

// BeginHumanWait pauses the group's budgets until every overlapping wait ends.
func (g *Group) BeginHumanWait() func() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.waiting++
	if g.waiting == 1 {
		for budget := range g.members {
			g.members[budget] = budget.BeginHumanWait()
		}
	}
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.waiting--
		if g.waiting == 0 {
			for budget, end := range g.members {
				end()
				g.members[budget] = func() {}
			}
		}
	})
}
