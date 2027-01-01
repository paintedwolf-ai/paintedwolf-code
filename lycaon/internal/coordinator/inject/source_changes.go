package inject

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
)

// SourceChangeFile is one file another actor changed since the session's
// previous turn, grouped from the ledger effects in that window.
type SourceChangeFile struct {
	// Handle cites this row. Briefs stored without one render no handle.
	Handle string `json:"handle,omitempty"`
	// Path is the canonical display path (@label-qualified off the primary root).
	Path string `json:"path,omitempty"`
	// Actor is the sourceledger.ActorClass spelling for the file's newest
	// foreign effect in the window.
	Actor string `json:"actor,omitempty"`
	// Detail qualifies a foreign agent effect with its recorded label.
	Detail string `json:"detail,omitempty"`
	// Op is the newest effect's recorded change op.
	Op string `json:"op,omitempty"`
	// At is the newest effect's UTC clock time, fixed for byte-stability.
	At string `json:"at,omitempty"`
	// Effects counts the window's foreign effects on this file.
	Effects int `json:"effects,omitempty"`
	// WorkingSet marks a path the session read or wrote. Briefs stored without
	// the field render through the unflagged branch.
	WorkingSet bool `json:"working_set,omitempty"`
	// DuringYourCommand marks a file only the session's own command windows
	// touched. The ledger records that a window was open, not who wrote,
	// so the row names no actor. Rows with it follow every other row.
	DuringYourCommand bool `json:"during_your_command,omitempty"`
}

// SourceGitLine is one observed git ref movement inside the turn window,
// stated from the ledger's transition record.
type SourceGitLine struct {
	// Handle cites this row. Briefs stored without one render no handle.
	Handle string `json:"handle,omitempty"`
	// Root is the display label of the moved root; empty for the primary root.
	Root string `json:"root,omitempty"`
	// Kind is the SourceGitChangeKind wire spelling (checkout, commit, …).
	Kind string `json:"kind,omitempty"`
	// FromRef / ToRef are short branch names around the movement.
	FromRef string `json:"from_ref,omitempty"`
	ToRef   string `json:"to_ref,omitempty"`
	// FromCommit / ToCommit are abbreviated commit ids.
	FromCommit string `json:"from_commit,omitempty"`
	ToCommit   string `json:"to_commit,omitempty"`
	// Detail is git's own subject for the movement.
	Detail string `json:"detail,omitempty"`
	// At is the movement's UTC clock time, fixed for byte-stability.
	At string `json:"at,omitempty"`
}

// SourceChangeBrief is the host-stated record of what other actors changed
// between the previous turn boundary and this one. Empty means the window held
// no foreign change or no baseline exists; a failed read sets Unread instead.
// It is stored on the turn it opened, so its JSON shape is durable.
type SourceChangeBrief struct {
	// Files itemizes changes up to the row cap: foreign changes with the working
	// set first, then the session's own command effects with the working set first.
	Files []SourceChangeFile `json:"files,omitempty"`
	// Git itemizes observed ref movements in the window, oldest first, so file
	// changes below read against their cause.
	Git []SourceGitLine `json:"git,omitempty"`
	// OtherFiles / OtherEffects count the foreign changes that did not fit in
	// Files.
	OtherFiles   int `json:"other_files,omitempty"`
	OtherEffects int `json:"other_effects,omitempty"`
	// OtherWorkingSet reports that a counted file is in the working set.
	OtherWorkingSet bool `json:"other_working_set,omitempty"`
	// Truncated reports that other actors' effects overflowed their cap, so a
	// row may be missing and the counts above are a floor. Briefs stored before
	// the classes were read apart set it for any overflow.
	Truncated bool `json:"truncated,omitempty"`
	// OwnTruncated reports that the session's own command effects overflowed
	// their cap. Every other actor's change was still read.
	OwnTruncated bool `json:"own_truncated,omitempty"`
	// Unread reports that part or all of the window could not be read. What is
	// listed was recorded; what is missing is unknown.
	Unread bool `json:"unread,omitempty"`
}

// Empty reports whether the brief carries nothing worth injecting.
func (b SourceChangeBrief) Empty() bool {
	return len(b.Files) == 0 && len(b.Git) == 0 && b.OtherFiles == 0 && !b.Truncated && !b.Unread
}

// OtherMayIncludeWorkingSet reports whether the counted files could be in the
// working set. A foreign last row says nothing about own command files counted
// behind it, so the builder records that. Briefs stored without the record had
// no third class, and there an unflagged last row means every working-set file
// was itemized.
func (b SourceChangeBrief) OtherMayIncludeWorkingSet() bool {
	if b.OtherFiles == 0 {
		return false
	}
	return b.OtherWorkingSet || (len(b.Files) > 0 && b.Files[len(b.Files)-1].WorkingSet)
}

// RenderSourceChangesBlock renders guidance/source-changes.md via Binding stem
// against the active turn Reader.
func RenderSourceChangesBlock(
	ctx context.Context,
	renderer *prompts.InjectRenderer,
	reader prompts.Reader,
	sessionID string,
	brief SourceChangeBrief,
) string {
	if renderer == nil || !reader.Valid() || brief.Empty() {
		return ""
	}
	citable := false
	files, commandFiles := make([]map[string]any, 0, len(brief.Files)), make([]map[string]any, 0, len(brief.Files))
	for _, f := range brief.Files {
		citable = citable || f.Handle != ""
		row := map[string]any{"handle": f.Handle, "path": f.Path, "op": f.Op, "at": f.At, "effects": f.Effects}
		if f.DuringYourCommand {
			commandFiles = append(commandFiles, row)
			continue
		}
		row["actor"], row["detail"] = f.Actor, f.Detail
		files = append(files, row)
	}
	git := make([]map[string]any, 0, len(brief.Git))
	for _, g := range brief.Git {
		citable = citable || g.Handle != ""
		git = append(git, map[string]any{
			"handle": g.Handle, "root": g.Root, "kind": g.Kind, "from_ref": g.FromRef, "to_ref": g.ToRef,
			"from_commit": g.FromCommit, "to_commit": g.ToCommit,
			"detail": g.Detail, "at": g.At,
		})
	}
	block, err := anchor.RenderInformWithReader(
		ctx, anchor.InjectSourceChanges, anchor.MatchContext{Surface: "coordinator", SessionID: sessionID},
		renderer, reader, map[string]any{
			"files": files, "command_files": commandFiles, "git": git, "other_files": brief.OtherFiles,
			"other_effects": brief.OtherEffects, "truncated": brief.Truncated, "own_truncated": brief.OwnTruncated,
			"unread":                        brief.Unread,
			"other_may_include_working_set": brief.OtherMayIncludeWorkingSet(),
			"citable":                       citable,
		},
	)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(block)
}
