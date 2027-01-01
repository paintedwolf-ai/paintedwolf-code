package sourcebrief

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/touchedpaths"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type Transcript interface {
	ReadSourceTurn(ctx context.Context, id string, number int) (messageview.SourceTurn, error)
}

type Turns interface {
	PutTurnSourceBrief(ctx context.Context, sessionID, openingMessageID string, mint evidence.SourceChangeMint) error
	TurnSourceBriefs(ctx context.Context, sessionID string) (map[string]string, error)
}

type Evidence interface {
	LoadLedger(ctx context.Context, sessionID string) (evidence.Ledger, error)
}

type Roots interface {
	HistoryRoots(context.Context, *api.Session) ([]projectroot.RootRef, error)
}

type Service struct {
	transcriptStore Transcript
	turnStore       Turns
	evidenceStore   Evidence
	roots           Roots
	history         tools.SourceHistory
	checkpoints     Checkpoints
}

func New(transcriptStore Transcript, turnStore Turns, evidenceStore Evidence, roots Roots) *Service {
	return &Service{transcriptStore: transcriptStore, turnStore: turnStore, evidenceStore: evidenceStore, roots: roots}
}
func (m *Service) SetSources(history tools.SourceHistory, checkpoints Checkpoints) {
	m.history = history
	m.checkpoints = checkpoints
}

const (
	// sourceChangeBriefEffectCap bounds the effects read per class for one
	// window. An overflowing class renders as truncated, never as a complete count.
	sourceChangeBriefEffectCap = 400
	// sourceChangeBriefFileCap bounds the itemized rows across both classes.
	sourceChangeBriefFileCap = 20
	// sourceChangeBriefGitCap bounds itemized ref movements per window.
	sourceChangeBriefGitCap = 10
)

type Checkpoints interface {
	TurnCheckpoint(context.Context, string, string, int) (sourceledger.Checkpoint, bool, error)
}

// Record stores the source-change brief a coordinator turn
// opens with; assembly restates it unchanged on every later call.
func (m *Service) Record(ctx context.Context, sess *api.Session, openingMessageID string) {
	if m == nil || sess == nil || strings.TrimSpace(openingMessageID) == "" || !surface.IsCoordinatorSession(sess) || sess.IsWorkerChild() {
		return
	}
	brief := m.Build(ctx, sess)
	if brief.Empty() {
		return
	}
	mint := func(firstOrdinal int) (string, []evidence.Record, error) {
		cited, records := citableBrief(brief, firstOrdinal)
		raw, err := json.Marshal(cited)
		return string(raw), records, err
	}
	if err := m.turnStore.PutTurnSourceBrief(ctx, sess.ID, openingMessageID, mint); err != nil {
		slog.WarnContext(ctx, "source change brief not recorded", "session_id", sess.ID, "err", err)
	}
}

// Recorded returns the session's recorded briefs keyed by the message
// that opened each turn. A brief that cannot be read is returned as unread; when
// none can, the running turn's stands for them.
func (m *Service) Recorded(ctx context.Context, sess *api.Session) map[string]inject.SourceChangeBrief {
	if m == nil || m.turnStore == nil || sess == nil {
		return nil
	}
	recorded, err := m.turnStore.TurnSourceBriefs(ctx, sess.ID)
	if err != nil {
		return m.unreadOpening(ctx, sess, err)
	}
	if len(recorded) == 0 {
		return nil
	}
	out := make(map[string]inject.SourceChangeBrief, len(recorded))
	for openingID, raw := range recorded {
		var brief inject.SourceChangeBrief
		if err := json.Unmarshal([]byte(raw), &brief); err != nil {
			brief = unreadBrief(ctx, sess, "stored brief", err)
		}
		if !brief.Empty() {
			out[openingID] = brief
		}
	}
	return out
}

func (m *Service) unreadOpening(ctx context.Context, sess *api.Session, cause error) map[string]inject.SourceChangeBrief {
	brief := unreadBrief(ctx, sess, "stored briefs", cause)
	if m.transcriptStore == nil {
		return nil
	}
	turn, err := m.transcriptStore.ReadSourceTurn(ctx, sess.ID, 0)
	if err != nil || turn.Number < 2 || turn.OpeningMessageID == "" {
		return nil
	}
	return map[string]inject.SourceChangeBrief{turn.OpeningMessageID: brief}
}

func unreadBrief(ctx context.Context, sess *api.Session, part string, err error) inject.SourceChangeBrief {
	slog.WarnContext(ctx, "source changes not read", "session_id", sess.ID, "part", part, "err", err)
	return inject.SourceChangeBrief{Unread: true}
}

// Build fixes the foreign-change window at turn start.
// Missing boundaries leave the baseline unknown; a failed read is stated.
func (m *Service) Build(ctx context.Context, sess *api.Session) inject.SourceChangeBrief {
	if m == nil || sess == nil || sess.ProjectID == "" {
		return inject.SourceChangeBrief{}
	}
	reader := m.history
	if reader.Files == nil || reader.Git == nil || reader.Authorship == nil || m.checkpoints == nil || (m.transcriptStore == nil || m.turnStore == nil || m.evidenceStore == nil) {
		return inject.SourceChangeBrief{}
	}
	turnSource, err := m.transcriptStore.ReadSourceTurn(ctx, sess.ID, 0)
	if err != nil {
		return unreadBrief(ctx, sess, "turn", err)
	}
	turn := turnSource.Number
	if turn < 2 {
		return inject.SourceChangeBrief{}
	}
	current, foundCurrent, err := m.checkpoints.TurnCheckpoint(ctx, sess.ProjectID, sess.ID, turn)
	if err != nil {
		return unreadBrief(ctx, sess, "turn boundary", err)
	}
	previous, foundPrevious, err := m.checkpoints.TurnCheckpoint(ctx, sess.ProjectID, sess.ID, turn-1)
	if err != nil {
		return unreadBrief(ctx, sess, "previous turn boundary", err)
	}
	if !foundCurrent || !foundPrevious {
		return inject.SourceChangeBrief{}
	}
	in := sourceChangeBriefInputs{SessionID: sess.ID, ActiveRootID: sess.WorkspaceRootID}
	note := func(part string, err error) {
		if err != nil {
			in.Unread = unreadBrief(ctx, sess, part, err).Unread
		}
	}
	// Each class has its own cap, so a build's output cannot fill the page a
	// person's edit is on.
	readClass := func(part string, duringCommand bool) ([]sourceledger.Effect, bool) {
		effects, err := reader.Files.EffectsForBriefClass(
			ctx, sess.ProjectID, sess.ID, duringCommand, previous.CreatedOrdinal, current.CreatedOrdinal, sourceChangeBriefEffectCap+1,
		)
		note(part, err)
		if len(effects) > sourceChangeBriefEffectCap {
			return effects[:sourceChangeBriefEffectCap], true
		}
		return effects, false
	}
	foreign, foreignOverflow := readClass("other actors' changes", false)
	own, ownOverflow := readClass("command changes", true)
	in.Truncated, in.OwnTruncated = foreignOverflow, ownOverflow
	// Ref movements are part of the same window: a bare commit changes what
	// "since last commit" means even when no file byte moved.
	in.Transitions, err = reader.Git.GitTransitionsBetween(
		ctx, sess.ProjectID, previous.CreatedOrdinal, current.CreatedOrdinal, sourceChangeBriefGitCap,
	)
	note("git movements", err)
	if len(foreign) == 0 && len(own) == 0 && len(in.Transitions) == 0 {
		return inject.SourceChangeBrief{Unread: in.Unread}
	}
	// Recorded paths mean nothing without the folders they are in.
	in.Roots, err = m.roots.HistoryRoots(ctx, sess)
	if err != nil {
		return unreadBrief(ctx, sess, "folders", err)
	}
	in.Effects = slices.Concat(foreign, own)
	in.Touched, err = m.sessionTouchedPaths(ctx, sess, reader, in.Roots)
	if err != nil {
		in.TouchedUnread = true
		slog.WarnContext(ctx, "files the session touched not read", "session_id", sess.ID, "err", err)
	}
	return assembleSourceChangeBrief(in)
}

type sourceChangeBriefInputs struct {
	Effects      []sourceledger.Effect
	Transitions  []sourceledger.GitTransition
	Truncated    bool
	OwnTruncated bool
	Unread       bool
	SessionID    string
	Roots        []projectroot.RootRef
	ActiveRootID string
	Touched      map[string]bool
	// TouchedUnread reports that Touched may lack files the session touched.
	TouchedUnread bool
}

// fileGroups collects one class of effects per file. Effects arrive newest
// first, so a group's first effect is its newest and order is newest-file first.
type fileGroups struct {
	byFile map[string]*fileGroup
	order  []string
}

type fileGroup struct {
	newest  sourceledger.Effect
	effects int
}

func newFileGroups() *fileGroups {
	return &fileGroups{byFile: make(map[string]*fileGroup)}
}

func (g *fileGroups) add(effect sourceledger.Effect) {
	if group, seen := g.byFile[effect.FileID]; seen {
		group.effects++
		return
	}
	g.byFile[effect.FileID] = &fileGroup{newest: effect, effects: 1}
	g.order = append(g.order, effect.FileID)
}

// assembleSourceChangeBrief itemizes changed files up to the row cap: foreign
// changes first, working set leading, then files only the session's own command
// windows touched, so a build's output cannot displace a person's edit. Files
// that did not fit are counted. Observed ref movements precede their file effects.
func assembleSourceChangeBrief(in sourceChangeBriefInputs) inject.SourceChangeBrief {
	brief := inject.SourceChangeBrief{Truncated: in.Truncated, OwnTruncated: in.OwnTruncated, Unread: in.Unread}
	for i := len(in.Transitions) - 1; i >= 0; i-- {
		brief.Git = append(brief.Git, sourceGitLine(in.Roots, in.Transitions[i]))
	}
	foreign, own := newFileGroups(), newFileGroups()
	for _, effect := range in.Effects {
		if effect.BranchID.IsWorker() {
			continue
		}
		if effect.ActorClassFor(in.SessionID) == sourceledger.ActorYou {
			continue
		}
		if effect.DuringCommandOf(in.SessionID) {
			own.add(effect)
			continue
		}
		foreign.add(effect)
	}
	itemize := func(groups *fileGroups, workingSet, duringCommand bool) {
		for _, fileID := range groups.order {
			group := groups.byFile[fileID]
			// A file another actor also changed is that actor's row.
			if _, shared := foreign.byFile[fileID]; duringCommand && shared {
				continue
			}
			display := projectroot.DisplayPath(in.Roots, in.ActiveRootID, group.newest.RootID, group.newest.Path)
			if in.Touched[display] != workingSet {
				continue
			}
			if len(brief.Files) >= sourceChangeBriefFileCap {
				brief.OtherFiles++
				brief.OtherEffects += group.effects
				brief.OtherWorkingSet = brief.OtherWorkingSet || workingSet || in.TouchedUnread
				continue
			}
			brief.Files = append(brief.Files, inject.SourceChangeFile{
				Path:              display,
				Actor:             string(group.newest.ActorClassFor(in.SessionID)),
				Detail:            group.newest.ActorDisplay(in.SessionID),
				Op:                string(group.newest.Op),
				At:                group.newest.TS.UTC().Format("15:04") + " UTC",
				Effects:           group.effects,
				WorkingSet:        workingSet,
				DuringYourCommand: duringCommand,
			})
		}
	}
	itemize(foreign, true, false)
	itemize(foreign, false, false)
	itemize(own, true, true)
	itemize(own, false, true)
	return brief
}

// sessionTouchedPaths joins observed and authored paths. With an error, the
// paths are those that could be read.
func (m *Service) sessionTouchedPaths(
	ctx context.Context,
	sess *api.Session,
	reader tools.SourceHistory,
	roots []projectroot.RootRef,
) (map[string]bool, error) {
	paths, err := touchedpaths.List(ctx, sess.ProjectID, sess.ID, sess.WorkspaceRootID, roots, m.evidenceStore, reader.Authorship, 0)
	touched := make(map[string]bool, len(paths))
	for _, p := range paths {
		touched[projectroot.DisplayPath(roots, sess.WorkspaceRootID, p.RootID, p.RelPath)] = true
	}
	return touched, err
}

// sourceGitLine renders one transition as brief facts: abbreviated commits,
// short branch names, and git's own subject as the detail.
func sourceGitLine(roots []projectroot.RootRef, t sourceledger.GitTransition) inject.SourceGitLine {
	rootLabel := ""
	for _, root := range roots {
		if root.ID == t.RootID && root.Label != "" {
			rootLabel = "@" + root.Label
		}
	}
	return inject.SourceGitLine{
		Root: rootLabel, Kind: t.Kind,
		FromRef: t.FromRef, ToRef: t.ToRef,
		FromCommit: shortCommit(t.FromCommit), ToCommit: shortCommit(t.ToCommit),
		Detail: t.Detail,
		At:     t.ObservedTS.UTC().Format("15:04") + " UTC",
	}
}

func shortCommit(commit string) string {
	if len(commit) > 8 {
		return commit[:8]
	}
	return commit
}
