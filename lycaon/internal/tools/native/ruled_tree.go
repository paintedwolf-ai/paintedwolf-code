package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// RuledChange is one file or folder of a command that changes several. To is
// where it will lie, or "" when it stays where it is or is removed.
type RuledChange struct {
	Op   api.SourceChangeOp
	From projectpaths.Resolved
	To   string
	// Whole reports that a folder is taken with everything in it.
	Whole bool
	// Before and After are the contents, where the command has them before its
	// first change.
	Before, After []byte
	// Found reports that neither the command nor a person chose the name, which
	// for one comes from an archive.
	Found bool
}

// ReviewsTogether reports whether a change of this kind can hold a file that
// ReviewRuledChanges asks about.
func ReviewsTogether(tc tools.ToolContext, op api.SourceChangeOp, whole bool) bool {
	return len(tc.Files.PathRules) > 0 || op == api.SourceChangeOpRename && whole
}

// ReviewRuledChanges settles the path rules for every operand of one command
// before the first of them changes. A rule that denies any file refuses the
// whole command, and the files of rules that ask go on one card, with the files
// of a moved folder that steer agents. The returned context has the approved
// places open.
func ReviewRuledChanges(ctx context.Context, tc tools.ToolContext, memory *toolcontract.ProgramMemory, changes []RuledChange) (tools.ToolContext, error) {
	if !slices.ContainsFunc(changes, func(change RuledChange) bool { return ReviewsTogether(tc, change.Op, change.Whole) }) {
		return tc, nil
	}
	// The places that the command names are open for its own steps, each of
	// which would ask about them alone. Here they are asked about together.
	targets := pathrule.Close(tc.Files.PathRules)
	r := newRuledReview(tc, memory, "")
	r.sources, r.targets = targets, targets
	defer r.release()
	copies := false
	for _, change := range changes {
		r.op, r.before, r.after, r.found = change.Op, change.Before, change.After, change.Found
		r.entryOnly = change.Op == api.SourceChangeOpWrite && !change.Whole
		if change.Op == api.SourceChangeOpCreate && !copies {
			// The files that a copy names were asked about before it started,
			// and what it reads from them stays as the call has it.
			copies, r.sources = true, tc.Files.ClosedPlaces
		}
		// What a command writes need not exist. The step for any other missing
		// operand reports it.
		info, err := os.Lstat(change.From.Abs)
		if err != nil && change.Op != api.SourceChangeOpWrite {
			continue
		}
		if info != nil && info.IsDir() && !change.Whole && change.Op == api.SourceChangeOpCreate {
			continue
		}
		shown := len(r.changes)
		err = r.add(ctx, change.From.Abs, change.To, info)
		named := len(r.changes) > shown
		if err == nil && info != nil && info.IsDir() && change.Whole {
			r.steers = false
			err = r.walk(ctx, change.From.EffectLocation(), change.From.Abs, change.To)
			if err == nil && change.Op != api.SourceChangeOpCreate && (r.sources.AsksWhole(change.From.Abs) || r.targets.AsksWhole(change.To)) {
				// The step that takes the folder is reviewed as a change of the
				// folder, so this card names it with its files.
				err = r.take(ctx, change.From.Abs, change.To, info)
			} else if err == nil && r.steers && !named {
				// The step that moves the folder shows it with these files, and
				// this answer has to hold for both.
				err = r.show(ctx, change.From.Abs, change.To, info)
			}
		}
		if errors.Is(err, errRuleDenies) {
			break
		}
		if err != nil {
			return tc, err
		}
	}
	return r.settle(ctx)
}

// OpenForReview opens the places a command names where a rule asks about them,
// so that it can work out the change a person is shown. A rule that denies one
// refuses the command here. The caller settles every place with
// ReviewRuledChanges before it changes any or says what it read.
func OpenForReview(ctx context.Context, tc tools.ToolContext, memory *toolcontract.ProgramMemory, paths []string) (tools.ToolContext, error) {
	rules := pathrule.Close(tc.Files.PathRules)
	for _, path := range paths {
		rule, held := rules.At(path, pathrule.Write)
		if !held {
			continue
		}
		if !rule.Asks {
			return ReviewRuledChanges(ctx, tc, memory, []RuledChange{{Op: api.SourceChangeOpWrite, From: projectpaths.Resolved{Abs: path}}})
		}
		tc.Files.ClosedPlaces = tc.Files.ClosedPlaces.Open(path, pathrule.Write)
	}
	return tc, nil
}

// reviewRuledTree settles the path rules inside folder before a change takes it
// as a whole. to is where its entries will lie, or "" when they are removed.
func reviewRuledTree(ctx context.Context, tc tools.ToolContext, memory *toolcontract.ProgramMemory, op api.SourceChangeOp, folder projectpaths.Resolved, to string) (tools.ToolContext, error) {
	r := newRuledReview(tc, memory, op)
	defer r.release()
	if err := r.walk(ctx, folder.EffectLocation(), folder.Abs, to); err != nil && !errors.Is(err, errRuleDenies) {
		return tc, err
	}
	return r.settle(ctx)
}

// openRuledTree opens the files in folder that rules ask about and returns them,
// with those that steer agents, for the review of the change that takes the
// folder, so that one card shows both. A rule that denies one of them refuses
// the change here.
func openRuledTree(ctx context.Context, tc tools.ToolContext, memory *toolcontract.ProgramMemory, op api.SourceChangeOp, folder projectpaths.Resolved, to string) (tools.ToolContext, []tools.FileChange, error) {
	r := newRuledReview(tc, memory, op)
	defer r.release()
	if err := r.walk(ctx, folder.EffectLocation(), folder.Abs, to); err != nil && !errors.Is(err, errRuleDenies) {
		return tc, nil, err
	}
	if r.denied != nil || len(r.changes) > 0 && tc.Files.FileChangeReview == nil {
		tc, err := r.settle(ctx)
		return tc, nil, err
	}
	return r.open(), r.changes, nil
}

// ruledFilesIn are the files in folder that reviewRuledTree would ask about or
// refuse, for a caller that reviews them with its other changes.
func ruledFilesIn(ctx context.Context, tc tools.ToolContext, memory *toolcontract.ProgramMemory, op api.SourceChangeOp, location fseffect.Location, folder, to string) ([]tools.FileChange, error) {
	r := newRuledReview(tc, memory, op)
	defer r.release()
	if err := r.walk(ctx, location, folder, to); err != nil && !errors.Is(err, errRuleDenies) {
		return nil, err
	}
	return r.changes, nil
}

// ruledReview collects the files that path rules cover, or only the first that
// a rule denies. Of a moved folder it also collects the files that steer agents
// before or after the move, which the approval gate asks about by their place.
type ruledReview struct {
	tc            tools.ToolContext
	memory        *toolcontract.ProgramMemory
	op            api.SourceChangeOp
	before, after []byte
	found         bool
	// entryOnly leaves what lies below a place on the card closed. A folder that
	// an archive makes says nothing of the files that it puts there.
	entryOnly        bool
	sources, targets *pathrule.Closed
	// steersAgents classifies a place, and steers reports that a walk found one.
	steersAgents func(string) (hitl.AgentPolicyTarget, bool)
	steers       bool

	changes  []tools.FileChange
	denied   *pathrule.Rule
	opened   []ruledPlace
	releases []func()
}

type ruledPlace struct {
	path   string
	access pathrule.Access
	// alone opens the place without what lies below it.
	alone bool
}

// in returns the closed places after the approval of this one.
func (p ruledPlace) in(closed *pathrule.Closed) *pathrule.Closed {
	if p.alone {
		return closed.OpenEntry(p.path, p.access)
	}
	return closed.Open(p.path, p.access)
}

func newRuledReview(tc tools.ToolContext, memory *toolcontract.ProgramMemory, op api.SourceChangeOp) ruledReview {
	return ruledReview{tc: tc, memory: memory, op: op, sources: tc.Files.ClosedPlaces, targets: tc.Files.ClosedPlaces}
}

func (r *ruledReview) release() {
	for _, release := range r.releases {
		release()
	}
}

// errRuleDenies ends the walk at the first file that a rule denies.
var errRuleDenies = errors.New("a path rule denies a file of the change")

// taken is what the change does to an entry where it lies now.
func (r *ruledReview) taken() pathrule.Access {
	if r.op == api.SourceChangeOpCreate {
		return pathrule.Read
	}
	return pathrule.Write
}

func (r *ruledReview) add(ctx context.Context, from, to string, info os.FileInfo) error {
	rule, held := r.sources.At(from, r.taken())
	if to != "" {
		if target, ruled := r.targets.At(to, pathrule.Write); ruled && (!held || !target.Asks) {
			rule, held = target, true
		}
	}
	if !held {
		return nil
	}
	if !rule.Asks {
		r.changes, r.denied = []tools.FileChange{r.change(from, to, info)}, &rule
		return errRuleDenies
	}
	return r.take(ctx, from, to, info)
}

// take puts an entry on the card and opens it for the steps after the answer.
func (r *ruledReview) take(ctx context.Context, from, to string, info os.FileInfo) error {
	if err := r.show(ctx, from, to, info); err != nil {
		return err
	}
	r.opened = append(r.opened, ruledPlace{from, r.taken(), r.entryOnly})
	r.sources = r.opened[len(r.opened)-1].in(r.sources)
	if to != "" {
		r.targets = r.targets.Open(to, pathrule.Write)
		r.opened = append(r.opened, ruledPlace{to, pathrule.Write, false})
	}
	return nil
}

// show puts an entry on the card.
func (r *ruledReview) show(ctx context.Context, from, to string, info os.FileInfo) error {
	release, err := r.memory.ReserveProgramState(ctx, int64(1024+2*(len(from)+len(to))))
	if err != nil {
		return err
	}
	r.releases = append(r.releases, release)
	r.changes = append(r.changes, r.change(from, to, info))
	return nil
}

// isSteering reports whether a moved file steers agents where it lies or will lie.
func (r *ruledReview) isSteering(from, to string) bool {
	if r.steersAgents == nil {
		r.steersAgents = hitl.AgentPolicyTargetClassifier(tools.ProjectWriteRoot(r.tc), tools.ConfineRootsForAction(r.tc)...)
	}
	_, steers := r.steersAgents(from)
	if !steers {
		_, steers = r.steersAgents(to)
	}
	return steers
}

// walk adds the entries below folder.
func (r *ruledReview) walk(ctx context.Context, location fseffect.Location, folder, to string) error {
	inside := r.sources.Below(folder) || to != "" && r.targets.Below(to)
	// A copy follows a link in the folder, which can lead to any place.
	follows := r.op == api.SourceChangeOpCreate
	moves := r.op == api.SourceChangeOpRename
	if !inside && !follows && !moves {
		return nil
	}
	root, err := fseffect.OpenReadRoot(location.Root)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	visit := func(rel string, info os.FileInfo) error {
		if rel == "." {
			return nil
		}
		target := to
		if to != "" {
			target = filepath.Join(to, rel)
		}
		from, shown := filepath.Join(folder, rel), len(r.changes)
		if inside || follows && info.Mode()&os.ModeSymlink != 0 {
			if err := r.add(ctx, from, target, info); err != nil {
				return err
			}
		}
		if !moves || info.IsDir() || !r.isSteering(from, target) {
			return nil
		}
		r.steers = true
		if len(r.changes) > shown {
			return nil
		}
		return r.show(ctx, from, target, info)
	}
	// A file that the host cannot reach steers no agent, and a rename needs no
	// access to it. A path rule inside has to be settled all the same.
	unread := func(string) bool { return !inside && !follows }
	return walkMutationTree(ctx, root, location.Rel, ".", nil, nil, unread, visit, nil, r.memory)
}

// settle asks about the collected files and opens what was approved.
func (r *ruledReview) settle(ctx context.Context) (tools.ToolContext, error) {
	tc := r.tc
	if len(r.changes) == 0 {
		return tc, nil
	}
	if tc.Files.FileChangeReview == nil {
		return tc, &toolrejection.ToolReject{Code: policycode.FileChangeApprovalUnavailable, Data: map[string]any{"path": r.changes[0].Path}}
	}
	if err := tc.ReviewRuledFiles(ctx, r.changes); err != nil {
		return tc, err
	}
	if r.denied != nil {
		// The gate refuses a denied file and names the rule. Without that
		// answer the change still does not go on.
		return tc, ruleDenies(r.changes[0].Path, *r.denied)
	}
	return r.open(), nil
}

// RefuseDenied refuses a command for the first of its files that a path rule
// denies. Files of rules that ask are asked about when they are read.
func RefuseDenied(tc tools.ToolContext, paths []string) error {
	for _, path := range paths {
		var ruled *projectpaths.PathRuleError
		if errors.As(projectpaths.AdmitRuledRead(tc, path), &ruled) && !ruled.Rule.Asks {
			return ruleDenies(path, ruled.Rule)
		}
	}
	return nil
}

func ruleDenies(path string, rule pathrule.Rule) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{Code: policycode.ApprovalRuleDenied, Data: map[string]any{
		"path": path, "rule_category": "path", "rule_pattern": rule.Named,
	}}
}

// open is the call with the collected places open.
func (r *ruledReview) open() tools.ToolContext {
	tc := r.tc
	for _, place := range r.opened {
		tc.Files.ClosedPlaces = place.in(tc.Files.ClosedPlaces)
	}
	return tc
}

func (r *ruledReview) change(from, to string, info os.FileInfo) tools.FileChange {
	change := tools.FileChange{Path: to, FromPath: from, Removes: r.op == api.SourceChangeOpDelete, Announced: true, FoundName: r.found}
	if to == "" {
		change.Path, change.FromPath = from, ""
	}
	change.Preview = api.ApprovalFileChange{Path: change.Path, FromPath: change.FromPath, Operation: string(r.op)}
	if root, rel, ok := r.tc.SourceLocation(change.Path); ok {
		change.Preview.RootID, change.Preview.Path = root.ID, rel
		if at, rel, ok := r.tc.SourceLocation(change.FromPath); ok && at.ID == root.ID {
			change.Preview.FromPath = rel
		}
	}
	switch {
	case r.before != nil || r.after != nil:
		showContents(&change.Preview, r.tc, r.before, r.after)
	case info == nil:
	case info.IsDir():
		change.Preview.PreviewNote = "This changes a directory."
	case info.Mode().IsRegular():
		change.Preview.BeforeBytes = info.Size()
		change.Preview.PreviewNote = tools.PreviewSizeOnly
	}
	return change
}
