package pythondocuments

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strconv"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// planEntry is one file or folder in the settlement plan. An entry that stood
// on the host when the program began keeps that identity through every rename,
// so its base revision never depends on what stands at a path later.
type planEntry struct {
	node *overlayNode
	kind nodeKind
	host *pythonruntime.CanonicalTarget // where it stood before the program; nil when created
	seq  uint64

	// Where the entry is while the plan is carried out: inside another entry,
	// or in a folder that the program left where it was.
	in   *planEntry
	at   pythonruntime.CanonicalTarget // path when in is nil
	name string                        // exact name when in is set

	final    pythonruntime.CanonicalTarget
	parent   *planEntry // final folder when that is an entry
	removed  bool
	move     bool
	work     bool // something is published before the entry is in its final state
	done     bool
	staged   bool
	consumer *planEntry // takes the place of a removed file in one step
	template survivingMutation
}

// place names one entry of a folder. The folder is an entry, or the key of one
// that the program left where it was.
type place struct {
	in   *planEntry
	dir  CanonicalKey
	name string
}

type parentFolder struct {
	entry  *planEntry
	target pythonruntime.CanonicalTarget
}

type settlePlan struct {
	a        *OverlayAdapter
	entries  []*planEntry // with work, in recorded order
	times    []survivingMutation
	occupied map[place]*planEntry
	contents map[*planEntry]map[*planEntry]bool
	used     map[CanonicalKey]bool
	out      []survivingMutation
}

func (e *planEntry) current() pythonruntime.CanonicalTarget {
	if e.in == nil {
		return e.at
	}
	target := e.in.current()
	target.RelPath = path.Join(target.RelPath, e.name)
	target.DocumentID, target.EntryID = "", ""
	return target
}

func (p *settlePlan) placeOf(in *planEntry, target pythonruntime.CanonicalTarget) place {
	dir, name := p.a.mounts.splitTarget(target)
	if in != nil {
		return place{in: in, name: name}
	}
	return place{dir: dir, name: name}
}

func (p *settlePlan) currentPlace(e *planEntry) place { return p.placeOf(e.in, e.current()) }

func (p *settlePlan) finalPlace(e *planEntry) place { return p.placeOf(e.parent, e.final) }

// unsettled returns the outermost entry on e's final path that still has work.
func (e *planEntry) unsettled() *planEntry {
	var open *planEntry
	for ; e != nil; e = e.parent {
		if e.work && !e.done {
			open = e
		}
	}
	return open
}

// planSettlementLocked compares the files and folders that the program found
// with those it leaves, and lists the publications that lead from one to the
// other. Each one names paths as they are when its turn comes.
func (a *OverlayAdapter) planSettlementLocked(ctx context.Context) ([]survivingMutation, error) {
	p := &settlePlan{
		a:        a,
		occupied: make(map[place]*planEntry),
		contents: make(map[*planEntry]map[*planEntry]bool),
		used:     make(map[CanonicalKey]bool),
	}
	p.collectLocked()
	if err := p.order(ctx); err != nil {
		return nil, err
	}
	return p.out, nil
}

func (p *settlePlan) collectLocked() {
	a := p.a
	byKey := make(map[CanonicalKey]*planEntry, len(a.overlay))
	byHost := make(map[CanonicalKey]*planEntry, len(a.overlay)+len(a.removed))
	all := make([]*planEntry, 0, len(a.overlay)+len(a.removed))
	for k, n := range a.overlay {
		if k.Namespace != pythonruntime.NamespaceWorkspace || n.kind == nodeTombstone {
			continue
		}
		n.mu.Lock()
		e := &planEntry{node: n, kind: n.kind, host: n.host, seq: n.mutationSeq, final: n.target}
		var preservedOriginPath string
		if n.keptHostContent && n.hostPath != "" {
			preservedOriginPath = n.hostPath
		}
		e.template = survivingMutation{
			node: n, seq: n.mutationSeq, isDir: n.kind == nodeDir, mode: n.mode,
			parentOpID: n.parentOpID, writeOriginFrame: n.writeOriginFrame, flushCloseFrame: n.flushCloseFrame,
			origin: n.origin.Clone(), originTracked: n.originTracked, preservedOriginPath: preservedOriginPath,
		}
		if n.kind != nodeDir {
			e.template.data = append([]byte(nil), n.data...)
			e.template.hasModifiedBytes = n.contentModified || n.host == nil
		} else if n.host == nil {
			e.template.mode = 0
			if n.modeExplicit {
				e.template.mode = n.mode.Perm()
			}
		}
		if times, ok := n.timeMutationLocked(k); ok {
			times.entry = e
			p.times = append(p.times, times)
		}
		n.mu.Unlock()
		byKey[k] = e
		all = append(all, e)
	}
	for _, r := range a.removed {
		e := &planEntry{node: r, kind: r.kind, host: r.host, seq: r.mutationSeq, removed: true}
		e.template = survivingMutation{node: r, seq: r.mutationSeq, isDir: r.kind == nodeDir, parentOpID: r.parentOpID}
		all = append(all, e)
	}
	for _, e := range all {
		if e.host != nil {
			byHost[a.mounts.canonicalKey(*e.host)] = e
		}
	}

	finals := make(map[place]*planEntry)
	for _, e := range all {
		if e.host != nil {
			dir, _ := a.mounts.splitTarget(*e.host)
			e.in, e.at, e.name = byHost[dir], *e.host, path.Base(cleanRelPath(e.host.RelPath))
			p.used[a.mounts.canonicalKey(*e.host)] = true
		}
		if e.removed {
			e.work = true
			continue
		}
		dir, _ := a.mounts.splitTarget(e.final)
		e.parent = byKey[dir]
		p.used[a.mounts.canonicalKey(e.final)] = true
		if e.host != nil {
			from, _ := a.mounts.splitTarget(*e.host)
			sameFolder := e.in == e.parent && (e.in != nil || from == dir)
			e.move = !sameFolder || e.name != path.Base(cleanRelPath(e.final.RelPath))
		}
		e.work = e.host == nil || e.move || e.template.hasModifiedBytes
		if e.work {
			finals[p.finalPlace(e)] = e
		}
	}
	for _, e := range all {
		if !e.work {
			continue
		}
		p.entries = append(p.entries, e)
		if e.host != nil {
			p.enter(e)
		}
		if e.removed && e.kind != nodeDir {
			// A new file replaces the old one in one step; so does any file or
			// link that is moved there.
			next := finals[p.currentPlace(e)]
			if next != nil && next.kind != nodeDir && (next.move || next.host == nil && next.kind == e.kind) {
				e.consumer = next
			}
		}
	}
	sort.Slice(p.entries, func(i, j int) bool { return p.before(p.entries[i], p.entries[j]) })
	sort.Slice(p.times, func(i, j int) bool {
		if p.times[i].seq != p.times[j].seq {
			return p.times[i].seq < p.times[j].seq
		}
		return p.times[i].key.RelPath < p.times[j].key.RelPath
	})
}

func (p *settlePlan) before(a, b *planEntry) bool {
	if a.seq != b.seq {
		return a.seq < b.seq
	}
	return a.current().RelPath+a.final.RelPath < b.current().RelPath+b.final.RelPath
}

func (p *settlePlan) enter(e *planEntry) {
	p.occupied[p.currentPlace(e)] = e
	if e.in != nil {
		if p.contents[e.in] == nil {
			p.contents[e.in] = make(map[*planEntry]bool)
		}
		p.contents[e.in][e] = true
	}
}

func (p *settlePlan) leave(e *planEntry) {
	if at := p.currentPlace(e); p.occupied[at] == e {
		delete(p.occupied, at)
	}
	if e.in != nil {
		delete(p.contents[e.in], e)
	}
}

// blocker returns the entry that must act before e can. inTheWay is set when
// moving that entry aside would be enough.
func (p *settlePlan) blocker(e *planEntry) (other *planEntry, inTheWay bool) {
	if e.removed {
		for child := range p.contents[e] {
			if other == nil || p.before(child, other) {
				other = child
			}
		}
		return other, other != nil
	}
	if open := e.parent.unsettled(); open != nil {
		return open, false
	}
	if other = p.occupied[p.finalPlace(e)]; other == nil || other == e || other.consumer == e {
		return nil, false
	}
	return other, true
}

func (p *settlePlan) order(ctx context.Context) error {
	first, times := 0, 0
	for {
		for first < len(p.entries) && p.entries[first].done {
			first++
		}
		if first == len(p.entries) {
			break
		}
		var next *planEntry
		for _, e := range p.entries[first:] {
			if e.done || e.consumer != nil {
				continue
			}
			if other, _ := p.blocker(e); other == nil {
				next = e
				break
			}
		}
		if next == nil {
			if err := p.stageOne(ctx); err != nil {
				return err
			}
			continue
		}
		// File times that were set earlier and wait for nothing keep their turn.
		for times < len(p.times) && p.times[times].seq < next.seq && !p.times[times].isDir && p.times[times].entry.unsettled() == nil {
			p.out = append(p.out, p.times[times])
			times++
		}
		p.publish(next)
	}
	rest := p.times[times:]
	for _, folders := range []bool{false, true} {
		for _, m := range rest {
			if m.isDir == folders {
				p.out = append(p.out, m)
			}
		}
	}
	return nil
}

func (p *settlePlan) publish(e *planEntry) {
	m := e.template
	m.entry = e
	switch {
	case e.removed:
		m.op, m.target = pythonruntime.WorkspaceDelete, e.current()
	case e.move:
		source := e.current()
		m.op, m.source, m.target, m.stagedSource = pythonruntime.WorkspaceMove, &source, e.final, e.staged
	case e.host != nil:
		m.op, m.target = pythonruntime.WorkspaceWrite, e.final
		if base, _ := p.a.pins.pinnedBase(*e.host); base.Absent { // so far only in the editor
			m.op = pythonruntime.WorkspaceCreate
		}
	case e.kind == nodeDir:
		m.op, m.target = pythonruntime.WorkspaceMkdir, e.final
	default:
		m.op, m.target = pythonruntime.WorkspaceCreate, e.final
	}
	m.key = p.a.mounts.canonicalKey(m.target)
	if e.host != nil {
		m.addParent(e.in)
		if !e.removed && p.occupied[p.finalPlace(e)] == e {
			m.replaces = e // only the spelling of its name changes
		}
		p.leave(e)
	}
	if !e.removed {
		m.addParent(e.parent)
		if old := p.occupied[p.finalPlace(e)]; old != nil && old != e {
			m.replaces = old
			p.leave(old)
			old.done = true
			if m.op == pythonruntime.WorkspaceCreate {
				m.op = pythonruntime.WorkspaceWrite
			}
		}
		e.in, e.at, e.name = e.parent, e.final, path.Base(cleanRelPath(e.final.RelPath))
	}
	e.done = true
	p.out = append(p.out, m)
}

func (m *survivingMutation) addParent(e *planEntry) {
	if e != nil && (len(m.parents) == 0 || m.parents[0].entry != e) {
		m.parents = append(m.parents, parentFolder{e, e.current()})
	}
}

// stageOne moves one entry of a circular wait to a free name outside every
// folder that the program changed.
func (p *settlePlan) stageOne(ctx context.Context) error {
	var trail []*planEntry
	seen := make(map[*planEntry]int)
	inTheWay := make(map[*planEntry]bool)
	var cur *planEntry
	for _, e := range p.entries {
		if !e.done && e.consumer == nil {
			cur = e
			break
		}
	}
	for cur != nil {
		if start, ok := seen[cur]; ok {
			trail = trail[start:]
			break
		}
		seen[cur] = len(trail)
		trail = append(trail, cur)
		next, aside := p.blocker(cur)
		if next != nil && aside {
			inTheWay[next] = true
		}
		cur = next
	}
	var pick *planEntry
	for _, e := range trail {
		if inTheWay[e] && e.move && !e.staged && (pick == nil || p.before(e, pick)) {
			pick = e
		}
	}
	if cur == nil || pick == nil {
		return errors.New("cannot order the workspace changes of the program")
	}
	outer := pick
	for outer.in != nil {
		outer = outer.in
	}
	source := pick.current()
	target, key, err := p.a.pickFreeStagingTarget(ctx, parentTarget(outer.at), path.Base(source.RelPath), p.used)
	if err != nil {
		return err
	}
	p.used[key] = true
	m := survivingMutation{
		key: key, seq: pick.seq, entry: pick, op: pythonruntime.WorkspaceMove, target: target, source: &source,
		mode: pick.template.mode, isDir: pick.template.isDir, stagingMove: true, parentOpID: pick.template.parentOpID,
		writeOriginFrame: pick.template.writeOriginFrame, flushCloseFrame: pick.template.flushCloseFrame,
	}
	m.addParent(pick.in)
	p.leave(pick)
	pick.in, pick.at, pick.staged = nil, target, true
	p.enter(pick)
	p.out = append(p.out, m)
	return nil
}

func (a *OverlayAdapter) pickFreeStagingTarget(ctx context.Context, dir pythonruntime.CanonicalTarget, base string, used map[CanonicalKey]bool) (pythonruntime.CanonicalTarget, CanonicalKey, error) {
	for attempt := 1; attempt <= 1000; attempt++ {
		cand := dir
		cand.RelPath = path.Join(dir.RelPath, ".pw-swap-"+base+"-"+strconv.Itoa(attempt))
		key := a.mounts.canonicalKey(cand)
		if used[key] {
			continue
		}
		if a.store != nil {
			_, errno := a.store.StatDocument(ctx, cand)
			if errno == pythonruntime.ErrnoSuccess {
				continue
			}
			if errno != pythonruntime.ErrnoENOENT {
				return pythonruntime.CanonicalTarget{}, CanonicalKey{}, fmt.Errorf("probe staging path %s: %w", cand.RelPath, errno)
			}
		}
		return cand, key, nil
	}
	return pythonruntime.CanonicalTarget{}, CanonicalKey{}, fmt.Errorf("no free hidden staging name in %s for %s", dir.RelPath, base)
}

// recordRemovalLocked notes that a file or folder the program found is gone
// from its final result.
func (a *OverlayAdapter) recordRemovalLocked(node *overlayNode, parentOpID string) {
	if node.host == nil {
		return
	}
	if base, _ := a.pins.pinnedBase(*node.host); base.Absent {
		return
	}
	host := *node.host
	a.removed = append(a.removed, &overlayNode{
		kind: node.kind, target: node.target, host: &host,
		mutationSeq: a.allocSeqLocked(), parentOpID: parentOpID,
	})
}
